package gitlab

import (
	"bytes"
	"crypto/x509"
	"encoding/pem"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/xiefenga/batonic/internal/workspace"
)

const maxBundleBytes = 1 << 20

// LoadCA snapshots operator-selected certificates. Never reopen a user path
// during role startup or let the checkout supply trust on rotation.
func LoadCA(path, checkout string) (string, error) {
	invalid := failure("Use a trusted regular PEM file outside the checkout.")
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || strings.HasPrefix(path, `\\`) {
		return "", invalid
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > maxBundleBytes || (runtime.GOOS != "windows" && info.Mode().Perm()&0022 != 0) {
		return "", invalid
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil || !workspace.ExternalFile(checkout, path, resolved) {
		return "", invalid
	}
	f, err := os.Open(resolved)
	if err != nil {
		return "", invalid
	}
	defer func() { _ = f.Close() }()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return "", invalid
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBundleBytes+1))
	if err != nil || len(data) == 0 {
		return "", invalid
	}
	p := Project{CAPEM: string(data)}
	if _, err = p.roots(); err != nil {
		return "", err
	}
	return p.CAPEM, nil
}

func (p Project) roots() (*x509.CertPool, error) {
	if p.CAPEM == "" {
		return nil, nil
	}
	invalid := failure("Check the GitLab HTTPS trust bundle for valid CA or self-signed certificates.")
	if p.AllowHTTP || len(p.CAPEM) > maxBundleBytes {
		return nil, invalid
	}
	roots := x509.NewCertPool()
	now := time.Now()
	data := bytes.TrimSpace([]byte(p.CAPEM))
	for {
		// pem.Decode can skip malformed blocks. Require exactly one header
		// in each consumed segment and reject keys, comments and trailing junk.
		block, rest := pem.Decode(data)
		if block == nil || block.Type != "CERTIFICATE" || len(block.Headers) != 0 ||
			!bytes.HasPrefix(data, []byte("-----BEGIN CERTIFICATE-----")) ||
			bytes.Count(data[:len(data)-len(rest)], []byte("-----BEGIN")) != 1 {
			return nil, invalid
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil || now.Before(cert.NotBefore) || now.After(cert.NotAfter) {
			return nil, invalid
		}
		if cert.IsCA {
			if cert.KeyUsage != 0 && cert.KeyUsage&x509.KeyUsageCertSign == 0 {
				return nil, invalid
			}
		} else if !bytes.Equal(cert.RawIssuer, cert.RawSubject) || cert.CheckSignature(cert.SignatureAlgorithm, cert.RawTBSCertificate, cert.Signature) != nil {
			return nil, invalid
		}
		roots.AddCert(cert)
		data = bytes.TrimSpace(rest)
		if len(data) == 0 {
			return roots, nil
		}
	}
}
