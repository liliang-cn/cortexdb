package main

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"expvar"
	"fmt"
	"net"
	"net/http"
	"os"
	"time"

	"google.golang.org/grpc/credentials"
)

// Who can reach the server, and what they can do once they have: the checks
// made before a port is opened.

// envAllowNoAuth lets a server with no token and no keys listen past this
// machine, as -allow-no-auth does.
const envAllowNoAuth = "CORTEXDB_ALLOW_NO_AUTH"

// checkExposure refuses to open addr to other machines with no authentication:
// anyone who reached it could read and rewrite every memory.
func checkExposure(addr, token, keyFile string, allowNoAuth bool) error {
	if token != "" || keyFile != "" || allowNoAuth {
		return nil
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("listen address %q: %w", addr, err)
	}
	if ip := net.ParseIP(host); host == "localhost" || (ip != nil && ip.IsLoopback()) {
		return nil
	}
	return fmt.Errorf("%s is reachable from other machines and no authentication is set: "+
		"set CORTEXDB_GRPC_TOKEN or CORTEXDB_KEY_FILE, listen on 127.0.0.1, "+
		"or pass -allow-no-auth (%s=1) if something else controls who can connect", addr, envAllowNoAuth)
}

// loadTLS reads the server's certificate and key. Both empty is a plaintext
// server, which returns nil; one without the other is a mistake.
func loadTLS(certFile, keyFile string) (*tls.Config, error) {
	switch {
	case certFile == "" && keyFile == "":
		return nil, nil
	case certFile == "" || keyFile == "":
		return nil, errors.New("TLS needs both -tls-cert and -tls-key")
	}
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, fmt.Errorf("load TLS certificate: %w", err)
	}
	return &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}, nil
}

// pinnedCredentials is how the health probe reaches a TLS server beside it.
// It dials loopback, which a certificate issued for the server's public name
// does not cover, so it asks for exactly the certificate the server was given
// rather than for one that matches the address.
func pinnedCredentials(certFile string) (credentials.TransportCredentials, error) {
	pemBytes, err := os.ReadFile(certFile)
	if err != nil {
		return nil, fmt.Errorf("read TLS certificate: %w", err)
	}
	leaf, err := firstCertificate(pemBytes)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", certFile, err)
	}
	return credentials.NewTLS(&tls.Config{
		MinVersion: tls.VersionTLS12,
		// Verification is not skipped, it is replaced: the peer must present
		// this very certificate, and the handshake proves it holds its key.
		InsecureSkipVerify: true, //nolint:gosec // pinned below
		VerifyConnection: func(state tls.ConnectionState) error {
			if len(state.PeerCertificates) == 0 || !bytes.Equal(state.PeerCertificates[0].Raw, leaf.Raw) {
				return errors.New("the server's certificate is not the configured one")
			}
			return nil
		},
	}), nil
}

func firstCertificate(pemBytes []byte) (*x509.Certificate, error) {
	for {
		block, rest := pem.Decode(pemBytes)
		if block == nil {
			return nil, errors.New("holds no certificate")
		}
		if block.Type == "CERTIFICATE" {
			return x509.ParseCertificate(block.Bytes)
		}
		pemBytes = rest
	}
}

// newHTTPServer is the REST listener with limits on a client that is slow to
// send its headers or holds an idle connection. No write timeout: a long
// recall or a large export is a legitimate slow answer.
func newHTTPServer(addr string, handler http.Handler, tlsConfig *tls.Config) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		TLSConfig:         tlsConfig,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       2 * time.Minute,
		IdleTimeout:       2 * time.Minute,
	}
}

// expvarHandler is expvar.Handler without "cmdline": the process arguments
// can hold -token, and no caller needs them.
func expvarHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_, _ = fmt.Fprint(w, "{")
		sep := "\n"
		expvar.Do(func(kv expvar.KeyValue) {
			if kv.Key == "cmdline" {
				return
			}
			_, _ = fmt.Fprintf(w, "%s%q: %s", sep, kv.Key, kv.Value)
			sep = ",\n"
		})
		_, _ = fmt.Fprint(w, "\n}\n")
	})
}
