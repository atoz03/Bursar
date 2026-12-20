package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func newTurnstileTestServer(t *testing.T, response string, status int) (*Server, func()) {
	t.Helper()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Fatalf("ParseForm() error: %v", err)
		}
		if r.Form.Get("secret") != "test-secret" {
			t.Fatalf("secret=%q", r.Form.Get("secret"))
		}
		if r.Form.Get("response") != "test-token" {
			t.Fatalf("response=%q", r.Form.Get("response"))
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(response))
	}))
	s := NewServer(Config{
		TurnstileSiteKey:           "test-site-key",
		TurnstileSecretKey:         "test-secret",
		TurnstileExpectedHostnames: []string{"controller.example.org"},
	}, nil)
	s.turnstileVerifyURL = upstream.URL
	s.turnstileHTTPClient = upstream.Client()
	return s, upstream.Close
}

func TestVerifyTurnstile(t *testing.T) {
	t.Run("accepts expected action and internal hostname", func(t *testing.T) {
		s, closeServer := newTurnstileTestServer(t, `{"success":true,"hostname":"controller.example.org","action":"login"}`, http.StatusOK)
		defer closeServer()
		if err := s.verifyTurnstile(context.Background(), "test-token", "login"); err != nil {
			t.Fatalf("verifyTurnstile() error: %v", err)
		}
	})

	t.Run("rejects a token from another hostname", func(t *testing.T) {
		s, closeServer := newTurnstileTestServer(t, `{"success":true,"hostname":"example.com","action":"login"}`, http.StatusOK)
		defer closeServer()
		err := s.verifyTurnstile(context.Background(), "test-token", "login")
		if !errors.Is(err, errRegisterCaptchaInvalid) {
			t.Fatalf("error=%v, want captcha invalid", err)
		}
	})

	t.Run("reports upstream failures as unavailable", func(t *testing.T) {
		s, closeServer := newTurnstileTestServer(t, `{}`, http.StatusBadGateway)
		defer closeServer()
		err := s.verifyTurnstile(context.Background(), "test-token", "login")
		if !errors.Is(err, errAuthCaptchaUnavailable) {
			t.Fatalf("error=%v, want captcha unavailable", err)
		}
	})

	t.Run("reports an invalid secret as unavailable", func(t *testing.T) {
		s, closeServer := newTurnstileTestServer(t, `{"success":false,"error-codes":["invalid-input-secret"]}`, http.StatusOK)
		defer closeServer()
		err := s.verifyTurnstile(context.Background(), "test-token", "login")
		if !errors.Is(err, errAuthCaptchaUnavailable) {
			t.Fatalf("error=%v, want captcha unavailable", err)
		}
	})
}

func TestTurnstileEnabledForRequest(t *testing.T) {
	s := &Server{
		cfg: Config{
			TurnstileSiteKey:   "site-key",
			TurnstileSecretKey: "secret-key",
		},
	}
	cases := []struct {
		name string
		host string
		xfh  string
		want bool
	}{
		{name: "public domain", host: "dash.example.org", want: true},
		{name: "forwarded public domain over loopback", host: "127.0.0.1:8080", xfh: "dash.example.org", want: true},
		{name: "forwarded public domain over tailscale", host: "100.64.0.10:8080", xfh: "dash.example.org", want: true},
		{name: "localhost ssh tunnel", host: "localhost:8080", want: false},
		{name: "127.0.0.1 ssh tunnel", host: "127.0.0.1:8080", want: false},
		{name: "ipv6 loopback ssh tunnel", host: "[::1]:8080", want: false},
		{name: "tailscale ipv4", host: "100.64.0.10:8080", want: false},
		{name: "tailscale ipv6 ula", host: "[fd7a:115c:a1e0::1]:8080", want: false},
		{name: "tailscale magicdns", host: "console.example.ts.net:8080", want: false},
		{name: "private lan ipv4", host: "10.0.0.10:8080", want: false},
		{name: "public ip outside cgnat", host: "100.128.0.1:8080", want: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req, _ := http.NewRequest(http.MethodGet, "http://"+tc.host+"/api/auth/login/captcha", nil)
			req.Host = tc.host
			if tc.xfh != "" {
				req.Header.Set("X-Forwarded-Host", tc.xfh)
			}
			if got := s.turnstileEnabledForRequest(req); got != tc.want {
				t.Fatalf("host=%q xfh=%q: got %v, want %v", tc.host, tc.xfh, got, tc.want)
			}
		})
	}

	s.cfg.TurnstileExpectedHostnames = []string{"10.0.0.20"}
	req, _ := http.NewRequest(http.MethodGet, "http://10.0.0.20:8080/api/auth/login/captcha", nil)
	req.Host = "10.0.0.20:8080"
	if !s.turnstileEnabledForRequest(req) {
		t.Fatalf("explicitly configured TurnstileExpectedHostnames should still use Turnstile")
	}
}
