// SPDX-License-Identifier: Apache-2.0
// Copyright The HeimdallOS Authors.

// Package certs loads a TLS key pair from disk and reloads it when the files change,
// so that certificates renewed by cert-manager or similar tools are picked up
// without a restart.
package certs

import (
	"crypto/tls"
	"fmt"
	"os"
	"sync"
	"time"
)

// Reloader serves the current certificate through GetCertificate.
type Reloader struct {
	certFile, keyFile string

	mu      sync.Mutex
	cert    *tls.Certificate
	certMod time.Time
	keyMod  time.Time
}

// NewReloader loads the key pair once and returns an error if it is invalid.
func NewReloader(certFile, keyFile string) (*Reloader, error) {
	r := &Reloader{certFile: certFile, keyFile: keyFile}

	if _, err := r.load(); err != nil {
		return nil, err
	}

	return r, nil
}

func (r *Reloader) load() (*tls.Certificate, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	certInfo, err := os.Stat(r.certFile)
	if err != nil {
		if r.cert != nil {
			return r.cert, nil //nolint:nilerr
		}

		return nil, fmt.Errorf("error reading TLS certificate: %w", err)
	}

	keyInfo, err := os.Stat(r.keyFile)
	if err != nil {
		if r.cert != nil {
			return r.cert, nil //nolint:nilerr
		}

		return nil, fmt.Errorf("error reading TLS key: %w", err)
	}

	if r.cert != nil && certInfo.ModTime().Equal(r.certMod) && keyInfo.ModTime().Equal(r.keyMod) {
		return r.cert, nil
	}

	cert, err := tls.LoadX509KeyPair(r.certFile, r.keyFile)
	if err != nil {
		if r.cert != nil {
			// Files may be half-written during a rotation: keep serving the previous pair.
			return r.cert, nil //nolint:nilerr
		}

		return nil, fmt.Errorf("error loading TLS key pair: %w", err)
	}

	r.cert, r.certMod, r.keyMod = &cert, certInfo.ModTime(), keyInfo.ModTime()

	return r.cert, nil
}

// GetCertificate implements tls.Config.GetCertificate.
func (r *Reloader) GetCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	return r.load()
}
