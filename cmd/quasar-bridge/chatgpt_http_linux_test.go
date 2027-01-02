package main

import (
	"net"
	"net/http"
	"syscall"
	"testing"
)

func TestChatGPTTCPMSS(t *testing.T) {
	for _, value := range []string{"", "-1", "not-a-number", "535", "1461"} {
		t.Setenv("QUASAR_CHATGPT_TCP_MSS", value)
		if chatGPTHTTPClient() != nil {
			t.Fatalf("unexpected transport for %q", value)
		}
	}
	t.Setenv("QUASAR_CHATGPT_TCP_MSS", "1200")
	if c := newLLMClient(config{LLMAPI: "chat_completions"}, ""); c.HTTP != nil {
		if _, ok := c.HTTP.Transport.(*http.Transport); ok {
			t.Fatal("unrelated backend received ChatGPT TCP MSS transport")
		}
	}
	client := newLLMClient(config{LLMAPI: "chatgpt"}, "").HTTP
	if client == nil || client.Transport == http.DefaultTransport {
		t.Fatal("expected a dedicated ChatGPT transport")
	}
	if _, unwrapped := client.Transport.(*http.Transport); unwrapped {
		t.Fatal("expected ChatGPT transport to be wrapped with activity tracking")
	}
	tr := chatGPTHTTPTransport()
	if tr == nil {
		t.Fatal("expected ChatGPT base transport")
	}
	if tr.TLSClientConfig != nil && tr.TLSClientConfig.InsecureSkipVerify {
		t.Fatal("TLS verification disabled")
	}
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	conn, err := tr.DialContext(t.Context(), "tcp4", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	sock, err := conn.(*net.TCPConn).SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var mss int
	if e := sock.Control(func(fd uintptr) {
		mss, err = syscall.GetsockoptInt(int(fd), syscall.IPPROTO_TCP, syscall.TCP_MAXSEG)
	}); e != nil {
		t.Fatal(e)
	}
	if err != nil || mss < 1 || mss > 1200 {
		t.Fatalf("MSS=%d, err=%v", mss, err)
	}
}
