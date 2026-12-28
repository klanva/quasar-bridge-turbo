package main

import (
	"bytes"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func fixedNow() time.Time {
	return time.Date(2026, time.December, 27, 9, 15, 0, 0, time.UTC)
}

func TestRunContractMatches(t *testing.T) {
	noEnv := func(string) string { return "" }
	mskEnv := func(k string) string {
		if k == "TZ" {
			return "Europe/Moscow"
		}
		return ""
	}

	cases := []struct {
		name   string
		stdin  string
		args   []string
		getenv func(string) string
		want   string
	}{
		{
			name:   "full_v1_voice_time_tz_flag",
			stdin:  `{"version":1,"text":"Который час?","command":"fastpath","source":"rule","rule":"local_time","request_id":"request-17","input_type":"VoiceInput","speaker_key":"0123456789abcdef","wake_word_tag":"alice"}` + "\n",
			args:   []string{"-tz", "Europe/Moscow"},
			getenv: noEnv,
			want:   "Сейчас двенадцать часов пятнадцать минут.",
		},
		{
			name:   "tz_from_env",
			stdin:  `{"version":1,"text":"Какое сегодня число?","command":"fastpath","source":"classifier","input_type":"TextInput"}` + "\n",
			getenv: mskEnv,
			want:   "Сегодня воскресенье, двадцать седьмое декабря.",
		},
		{
			name:   "math_and_extra_future_meta_fields",
			stdin:  `{"version":1,"text":"Сколько будет 15 умножить на 24?","command":"fastpath","source":"rule","rule":"math","whisper":true,"extra":{"nested":1}}` + "\n",
			getenv: noEnv,
			want:   "Будет 360.",
		},
		{
			name:   "percentages",
			stdin:  `{"version":1,"text":"15 процентов от 200","command":"fastpath","source":"rule"}` + "\n",
			getenv: noEnv,
			want:   "Тридцать.",
		},
		{
			name:   "unit_conversion_mm",
			stdin:  `{"version":1,"text":"25 миллиметров в сантиметры","command":"fastpath","source":"rule"}` + "\n",
			getenv: noEnv,
			want:   "Это примерно 2,5 сантиметра.",
		},
		{
			name:   "new_year_countdown",
			stdin:  `{"version":1,"text":"Сколько дней осталось до Нового года?","command":"fastpath","source":"rule"}` + "\n",
			args:   []string{"-tz", "Europe/Moscow"},
			getenv: noEnv,
			want:   "До Нового года 5 дней.",
		},
		{
			name:   "omitted_version_manual_cli",
			stdin:  `{"text":"корень из 144"}` + "\n",
			getenv: noEnv,
			want:   "Двенадцать.",
		},
		{
			name:   "tz_equals_flag_syntax",
			stdin:  `{"version":1,"text":"Который час?"}` + "\n",
			args:   []string{"--tz=Europe/Moscow"},
			getenv: noEnv,
			want:   "Сейчас двенадцать часов пятнадцать минут.",
		},
		{
			name:  "tz_posix_env_fallback",
			stdin: `{"version":1,"text":"Сколько будет 2 плюс 2?"}` + "\n",
			getenv: func(k string) string {
				if k == "TZ" {
					return "MSK-3"
				}
				return ""
			},
			want: "Четыре.",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var out, errBuf bytes.Buffer
			code := run(strings.NewReader(tc.stdin), &out, &errBuf, tc.args, fixedNow, tc.getenv)
			if code != exitMatch {
				t.Fatalf("exit code = %d, want %d (stderr=%q)", code, exitMatch, errBuf.String())
			}
			if errBuf.Len() != 0 {
				t.Errorf("unexpected stderr on match: %q", errBuf.String())
			}
			raw := out.Bytes()
			if !utf8.Valid(raw) || bytes.IndexByte(raw, 0) >= 0 || len(raw) > maxCommandOutput {
				t.Fatalf("stdout violates upstream contract: len=%d validUTF8=%v", len(raw), utf8.Valid(raw))
			}
			if got := strings.TrimSpace(out.String()); got != tc.want {
				t.Fatalf("stdout = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestRunNoMatchAndPrivacy(t *testing.T) {
	secretPhrase := "Расскажи секрет my-private-token-999 про Токио"
	payload := `{"version":1,"text":"` + secretPhrase + `","command":"fastpath","source":"rule","request_id":"secret-req-42","speaker_key":"secret-speaker-key"}` + "\n"

	var out, errBuf bytes.Buffer
	code := run(strings.NewReader(payload), &out, &errBuf, []string{"-tz", "Europe/Moscow"}, fixedNow, nil)
	if code != exitNoMatch {
		t.Fatalf("exit code = %d, want %d", code, exitNoMatch)
	}
	if out.Len() != 0 {
		t.Fatalf("stdout must be empty on no-match, got %q", out.String())
	}
	stderr := errBuf.String()
	if !strings.Contains(stderr, "no fastpath match") {
		t.Fatalf("expected clear diagnostic on stderr, got %q", stderr)
	}
	for _, sensitive := range []string{"my-private-token-999", "secret-req-42", "secret-speaker-key", "Токио"} {
		if strings.Contains(stderr, sensitive) {
			t.Errorf("stderr leaked sensitive input %q: %q", sensitive, stderr)
		}
	}

	// Empty text also yields clean no-match without stdout.
	out.Reset()
	errBuf.Reset()
	code = run(strings.NewReader(`{"version":1,"text":"   ","command":"fastpath","source":"rule"}`+"\n"), &out, &errBuf, nil, fixedNow, nil)
	if code != exitNoMatch || out.Len() != 0 {
		t.Fatalf("empty text => code=%d stdout=%q stderr=%q", code, out.String(), errBuf.String())
	}

	// Status queries return no-match in standalone mode (no live bridge daemon).
	out.Reset()
	errBuf.Reset()
	code = run(strings.NewReader(`{"version":1,"text":"статус бриджа","command":"fastpath","source":"rule"}`+"\n"), &out, &errBuf, nil, fixedNow, nil)
	if code != exitNoMatch || out.Len() != 0 {
		t.Fatalf("status query => code=%d stdout=%q stderr=%q", code, out.String(), errBuf.String())
	}
}

func TestRunInvalidInputAndEdgeCases(t *testing.T) {
	cases := []struct {
		name  string
		stdin string
		args  []string
	}{
		{"empty_stdin", "", nil},
		{"whitespace_only", "   \n\t ", nil},
		{"invalid_json", `{"version":1,"text":`, nil},
		{"non_object_array", `["Который час?"]`, nil},
		{"non_object_string", `"Который час?"`, nil},
		{"trailing_garbage", `{"version":1,"text":"Привет"}{"extra":1}`, nil},
		{"unsupported_version_2", `{"version":2,"text":"Привет"}`, nil},
		{"unsupported_version_neg", `{"version":-1,"text":"Привет"}`, nil},
		{"float_version", `{"version":1.5,"text":"Привет"}`, nil},
		{"string_version", `{"version":"1","text":"Привет"}`, nil},
		{"non_string_text", `{"version":1,"text":123}`, nil},
		{"oversized_stdin", `{"version":1,"text":"` + strings.Repeat("а", maxCommandInput) + `"}`, nil},
		{"bad_flag", `{"version":1,"text":"Привет"}`, []string{"-unknown"}},
		{"tz_missing_value", `{"version":1,"text":"Привет"}`, []string{"-tz"}},
		{"positional_arg", `{"version":1,"text":"Привет"}`, []string{"extra-arg"}},
		{"invalid_tz", `{"version":1,"text":"Который час?"}`, []string{"-tz", "Invalid/Zone_Does_Not_Exist"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var out, errBuf bytes.Buffer
			code := run(strings.NewReader(tc.stdin), &out, &errBuf, tc.args, fixedNow, nil)
			if code != exitError {
				t.Fatalf("exit code = %d, want %d (stdout=%q stderr=%q)", code, exitError, out.String(), errBuf.String())
			}
			if out.Len() != 0 {
				t.Errorf("stdout must be empty on error, got %q", out.String())
			}
			if errBuf.Len() == 0 {
				t.Errorf("expected diagnostic on stderr")
			}
		})
	}
}

func TestCLIBinaryIntegration(t *testing.T) {
	name := "qb-fastpath"
	goBin := filepath.Join(runtime.GOROOT(), "bin", "go")
	if runtime.GOOS == "windows" {
		name += ".exe"
		goBin += ".exe"
	}
	bin := filepath.Join(t.TempDir(), name)
	build := exec.Command(goBin, "build", "-o", bin, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build failed: %v\n%s", err, out)
	}

	t.Run("match", func(t *testing.T) {
		cmd := exec.Command(bin, "-tz", "Europe/Moscow")
		cmd.Stdin = strings.NewReader(`{"version":1,"text":"Сколько будет 7 разделить на 2?","command":"fastpath","source":"rule","rule":"math","request_id":"req-1","input_type":"VoiceInput"}` + "\n")
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("unexpected error: %v (stderr=%q)", err, stderr.String())
		}
		if got := strings.TrimSpace(stdout.String()); got != "Будет 3,5." {
			t.Fatalf("stdout = %q, want %q", got, "Будет 3,5.")
		}
		if stderr.Len() != 0 {
			t.Errorf("unexpected stderr: %q", stderr.String())
		}
	})

	t.Run("no_match", func(t *testing.T) {
		cmd := exec.Command(bin)
		cmd.Stdin = strings.NewReader(`{"version":1,"text":"Расскажи про квантовую физику","command":"fastpath","source":"rule"}` + "\n")
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		err := cmd.Run()
		exitErr, ok := err.(*exec.ExitError)
		if !ok || exitErr.ExitCode() != exitNoMatch {
			t.Fatalf("expected exit %d, got err=%v stdout=%q stderr=%q", exitNoMatch, err, stdout.String(), stderr.String())
		}
		if stdout.Len() != 0 {
			t.Fatalf("expected empty stdout, got %q", stdout.String())
		}
		if !strings.Contains(stderr.String(), "no fastpath match") {
			t.Fatalf("unexpected stderr: %q", stderr.String())
		}
	})

	t.Run("invalid_json", func(t *testing.T) {
		cmd := exec.Command(bin)
		cmd.Stdin = strings.NewReader("{bad json\n")
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		err := cmd.Run()
		exitErr, ok := err.(*exec.ExitError)
		if !ok || exitErr.ExitCode() != exitError {
			t.Fatalf("expected exit %d, got err=%v stdout=%q stderr=%q", exitError, err, stdout.String(), stderr.String())
		}
		if stdout.Len() != 0 {
			t.Fatalf("expected empty stdout, got %q", stdout.String())
		}
	})
}

func BenchmarkRun(b *testing.B) {
	payloads := []struct {
		name string
		body string
	}{
		{"Time", `{"version":1,"text":"Который час?","command":"fastpath","source":"rule","rule":"fastpath"}` + "\n"},
		{"Math", `{"version":1,"text":"Сколько будет 15 умножить на 24?","command":"fastpath","source":"rule","rule":"fastpath"}` + "\n"},
		{"UnitMM", `{"version":1,"text":"25 миллиметров в сантиметры","command":"fastpath","source":"rule","rule":"fastpath"}` + "\n"},
		{"NoMatch", `{"version":1,"text":"Расскажи про историю астрономии","command":"fastpath","source":"rule","rule":"fastpath"}` + "\n"},
	}
	args := []string{"-tz", "Europe/Moscow"}
	for _, tc := range payloads {
		b.Run(tc.name, func(b *testing.B) {
			var out, errBuf bytes.Buffer
			b.ReportAllocs()
			for b.Loop() {
				out.Reset()
				errBuf.Reset()
				_ = run(strings.NewReader(tc.body), &out, &errBuf, args, fixedNow, nil)
			}
		})
	}
}
