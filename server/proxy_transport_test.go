package main

import (
	"crypto/x509"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestProxyTransportResumesTLSAcrossClients(t *testing.T) {
	const bodyBytes = 128 << 10
	resumed := make(chan bool, 2)
	upstream := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 2 {
			t.Error("expected HTTP/2")
		}
		resumed <- r.TLS.DidResume
		_, _ = io.WriteString(w, strings.Repeat("x", bodyBytes))
	}))
	upstream.EnableHTTP2 = true
	upstream.StartTLS()
	defer upstream.Close()
	roots := x509.NewCertPool()
	roots.AddCert(upstream.Certificate())
	pool := newSessionPool(Config{ProxyUser: "test", ProxyPass: "test"})
	t.Cleanup(func() {
		for _, session := range pool.sessions {
			session.getClient().CloseIdleConnections()
		}
	})

	for attempt := range 2 {
		client := buildSessionClient(&url.URL{Scheme: "http", Host: "proxy.invalid:823"}, pool)
		transport := client.Transport.(*http.Transport)
		transport.Proxy = nil
		transport.TLSClientConfig.RootCAs = roots
		client.Timeout = 5 * time.Second
		response, err := client.Get(upstream.URL)
		if err != nil {
			client.CloseIdleConnections()
			t.Fatal(err)
		}
		got, readErr := io.Copy(io.Discard, response.Body)
		response.Body.Close()
		client.CloseIdleConnections()
		if readErr != nil || got != bodyBytes {
			t.Fatalf("body larger than the receive window: bytes=%d, error=%v", got, readErr)
		}
		if got := <-resumed; got != (attempt == 1) {
			t.Fatalf("attempt %d: TLS resumed=%v", attempt, got)
		}
	}
}

func TestProxyRefusalKeepsStatusCode(t *testing.T) {
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(552)
	}))
	defer gateway.Close()
	proxy, _ := url.Parse(gateway.URL)
	client := buildSessionClient(proxy, &SessionPool{})
	defer client.CloseIdleConnections()
	if _, err := client.Get("https://example.invalid/"); err == nil || !strings.Contains(err.Error(), "proxy answered 552") {
		t.Fatalf("error = %v", err)
	}
}
