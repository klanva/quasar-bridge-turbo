// Command qb-fastpath is a standalone native routing command for quasar-bridge
// implementing the upstream router-command-action stdin/stdout JSON contract.
//
// Contract (quasar-bridge routing commands, version 1):
//   - Stdin: one UTF-8 JSON object (terminated by newline) with fields:
//     version, text, command, source, rule, speaker_key, wake_word_tag,
//     request_id, input_type. Unknown/future metadata fields are ignored.
//   - Stdout (exit 0): ready-to-speak UTF-8 text (<= 16 KiB, no NUL bytes),
//     terminated by newline.
//   - No match (exit 1): empty stdout; safe diagnostic ("no fastpath match")
//     on stderr without echoing user text or private metadata.
//   - Input/config error (exit 2): empty stdout; safe diagnostic on stderr.
package main

import (
	"bytes"
	"encoding/json/jsontext"
	"errors"
	"io"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/skrashevich/quasar-bridge/internal/fastpath"
)

const (
	exitMatch   = 0
	exitNoMatch = 1
	exitError   = 2

	maxCommandInput  = 64 << 10 // 64 KiB cap on stdin JSON payload
	maxCommandOutput = 16 << 10 // 16 KiB upstream stdout cap (internal/bridge/command.go)
)

var (
	errNotObject    = errors.New("stdin must be a JSON object")
	errInvalidJSON  = errors.New("invalid JSON input")
	errTrailingData = errors.New("trailing data after JSON object")
)

// commandInput mirrors upstream quasar-bridge internal/bridge/command.go.
type commandInput struct {
	Version     int
	Text        string
	Command     string
	Source      string
	Rule        string
	SpeakerKey  string
	WakeWordTag string
	RequestID   string
	InputType   string
}

func main() {
	os.Exit(run(os.Stdin, os.Stdout, os.Stderr, os.Args[1:], time.Now, os.Getenv))
}

func parseArgs(args []string) (tz string, err error) {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "-tz" || arg == "--tz":
			if i+1 >= len(args) {
				return "", errors.New("flag -tz requires a value")
			}
			i++
			tz = args[i]
		case strings.HasPrefix(arg, "-tz="):
			tz = strings.TrimPrefix(arg, "-tz=")
		case strings.HasPrefix(arg, "--tz="):
			tz = strings.TrimPrefix(arg, "--tz=")
		case strings.HasPrefix(arg, "-"):
			return "", errors.New("unknown flag")
		default:
			return "", errors.New("unexpected positional arguments")
		}
	}
	return tz, nil
}

func resolveLocation(flagTZ string, getenv func(string) string) (*time.Location, error) {
	if tz := strings.TrimSpace(flagTZ); tz != "" {
		loc, err := time.LoadLocation(tz)
		if err != nil {
			return nil, errors.New("invalid timezone")
		}
		return loc, nil
	}
	if getenv != nil {
		if envTZ := strings.TrimSpace(getenv("TZ")); envTZ != "" {
			if loc, err := time.LoadLocation(envTZ); err == nil {
				return loc, nil
			}
			// POSIX TZ formats (e.g. MSK-3) are handled natively by time.Local.
			return time.Local, nil
		}
	}
	return time.Local, nil
}

func decodeCommandInput(data []byte) (commandInput, error) {
	dec := jsontext.NewDecoder(bytes.NewReader(data))
	tok, err := dec.ReadToken()
	if err != nil {
		return commandInput{}, errInvalidJSON
	}
	if tok.Kind() != '{' {
		return commandInput{}, errNotObject
	}
	var in commandInput
	for dec.PeekKind() != '}' {
		keyTok, err := dec.ReadToken()
		if err != nil {
			return commandInput{}, errInvalidJSON
		}
		key := keyTok.String()
		switch key {
		case "version":
			valTok, err := dec.ReadToken()
			if err != nil {
				return commandInput{}, errInvalidJSON
			}
			switch valTok.Kind() {
			case '0':
				v, err := strconv.ParseInt(valTok.String(), 10, 64)
				if err != nil {
					return commandInput{}, errInvalidJSON
				}
				in.Version = int(v)
			case 'n':
				in.Version = 0
			default:
				return commandInput{}, errInvalidJSON
			}
		case "text", "command", "source", "rule", "speaker_key", "wake_word_tag", "request_id", "input_type":
			valTok, err := dec.ReadToken()
			if err != nil {
				return commandInput{}, errInvalidJSON
			}
			switch valTok.Kind() {
			case '"':
				val := valTok.String()
				switch key {
				case "text":
					in.Text = val
				case "command":
					in.Command = val
				case "source":
					in.Source = val
				case "rule":
					in.Rule = val
				case "speaker_key":
					in.SpeakerKey = val
				case "wake_word_tag":
					in.WakeWordTag = val
				case "request_id":
					in.RequestID = val
				case "input_type":
					in.InputType = val
				}
			case 'n':
				// Treat null optional/string field as empty string.
			default:
				return commandInput{}, errInvalidJSON
			}
		default:
			if err := dec.SkipValue(); err != nil {
				return commandInput{}, errInvalidJSON
			}
		}
	}
	if _, err := dec.ReadToken(); err != nil {
		return commandInput{}, errInvalidJSON
	}
	if _, err := dec.ReadToken(); !errors.Is(err, io.EOF) {
		return commandInput{}, errTrailingData
	}
	return in, nil
}

func run(stdin io.Reader, stdout, stderr io.Writer, args []string, nowFn func() time.Time, getenv func(string) string) int {
	tzFlag, err := parseArgs(args)
	if err != nil {
		_, _ = io.WriteString(stderr, err.Error()+"\n")
		return exitError
	}

	loc, err := resolveLocation(tzFlag, getenv)
	if err != nil {
		_, _ = io.WriteString(stderr, err.Error()+"\n")
		return exitError
	}

	raw, err := io.ReadAll(io.LimitReader(stdin, maxCommandInput+1))
	if err != nil {
		_, _ = io.WriteString(stderr, "cannot read stdin\n")
		return exitError
	}
	if len(raw) > maxCommandInput {
		_, _ = io.WriteString(stderr, "stdin exceeds 64 KiB limit\n")
		return exitError
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		_, _ = io.WriteString(stderr, "empty stdin\n")
		return exitError
	}

	in, err := decodeCommandInput(trimmed)
	if err != nil {
		_, _ = io.WriteString(stderr, err.Error()+"\n")
		return exitError
	}
	if in.Version != 0 && in.Version != 1 {
		_, _ = io.WriteString(stderr, "unsupported contract version "+strconv.Itoa(in.Version)+"\n")
		return exitError
	}

	now := time.Now()
	if nowFn != nil {
		now = nowFn()
	}
	answer, ok := fastpath.TryAtLocation(in.Text, loc, now, nil)
	if !ok {
		_, _ = io.WriteString(stderr, "no fastpath match\n")
		return exitNoMatch
	}
	answer = strings.TrimSpace(answer)
	if answer == "" || !utf8.ValidString(answer) || strings.IndexByte(answer, 0) >= 0 || len(answer)+1 > maxCommandOutput {
		_, _ = io.WriteString(stderr, "invalid fastpath output\n")
		return exitError
	}
	if _, err := io.WriteString(stdout, answer+"\n"); err != nil {
		_, _ = io.WriteString(stderr, "cannot write stdout\n")
		return exitError
	}
	return exitMatch
}
