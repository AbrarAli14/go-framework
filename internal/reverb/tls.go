package reverb

import (
	"crypto/tls"
	"encoding/pem"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// TLSConfig reads the certificate chain in the PEM file certificate and the
// private key in the PEM file key, or in certificate's file when key is
// empty, to serve wss:// and https:// with. Relative paths resolve against
// base.
func TLSConfig(certificate, key, base string) (*tls.Config, error) {
	certificate = resolve(base, certificate)
	chain, err := os.ReadFile(certificate)
	if err != nil {
		return nil, fmt.Errorf("failed to read the TLS certificate `%s`: %w", certificate, err)
	}
	if !holds(chain, func(kind string) bool { return kind == "CERTIFICATE" }) {
		return nil, fmt.Errorf("`%s` holds no TLS certificate", certificate)
	}

	privateKey := chain
	isKey := func(kind string) bool { return strings.HasSuffix(kind, "PRIVATE KEY") }
	if key == "" {
		if !holds(chain, isKey) {
			return nil, fmt.Errorf("`%s` holds no private key; set `REVERB_SERVER_TLS_KEY` to the key's file", certificate)
		}
	} else {
		key = resolve(base, key)
		if privateKey, err = os.ReadFile(key); err != nil {
			return nil, fmt.Errorf("failed to read the TLS private key `%s`: %w", key, err)
		}
		if !holds(privateKey, isKey) {
			return nil, fmt.Errorf("`%s` holds no private key", key)
		}
	}

	pair, err := tls.X509KeyPair(chain, privateKey)
	if err != nil {
		return nil, fmt.Errorf("the TLS certificate and private key don't belong together: %w", err)
	}

	return &tls.Config{
		Certificates: []tls.Certificate{pair},
		MinVersion:   tls.VersionTLS12,
		// Browsers open WebSockets over HTTP/1.1, so ALPN offers only it.
		NextProtos: []string{"http/1.1"},
	}, nil
}

func resolve(base, path string) string {
	if filepath.IsAbs(path) {
		return path
	}

	return filepath.Join(base, path)
}

// holds reports whether data holds a PEM block whose type is wanted.
func holds(data []byte, wanted func(kind string) bool) bool {
	for {
		var block *pem.Block
		if block, data = pem.Decode(data); block == nil {
			return false
		}
		if wanted(block.Type) {
			return true
		}
	}
}
