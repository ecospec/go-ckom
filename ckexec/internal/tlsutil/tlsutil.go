// Package tlsutil builds validated *tls.Config values for Layer 4 ClickHouse drivers.
package tlsutil

import (
	"cmp"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"os"

	"github.com/ecospec/go-ckom/ckexec"
)

// Config holds TLS/mTLS options shared by native and ckhttp drivers.
type Config struct {
	Config             *tls.Config
	Enabled            bool
	InsecureSkipVerify bool
	ServerName         string
	CAFile             string
	CertFile           string
	KeyFile            string
	CAPEM              []byte
	CertPEM            []byte
	KeyPEM             []byte
}

// Build constructs a cloned *tls.Config (MinVersion TLS 1.2) or returns (nil, nil) when TLS is disabled.
func Build(c Config) (*tls.Config, error) {
	if c.Config == nil && !c.Enabled && !c.InsecureSkipVerify && c.ServerName == "" &&
		c.CAFile == "" && c.CertFile == "" && c.KeyFile == "" && len(c.CAPEM)+len(c.CertPEM)+len(c.KeyPEM) == 0 {
		return nil, nil
	}
	t := &tls.Config{MinVersion: tls.VersionTLS12}
	if c.Config != nil {
		t = c.Config.Clone()
	}
	t.InsecureSkipVerify = t.InsecureSkipVerify || c.InsecureSkipVerify
	t.ServerName = cmp.Or(c.ServerName, t.ServerName)
	load := func(file string, pem []byte) ([]byte, error) {
		if file == "" {
			return pem, nil
		}
		if len(pem) != 0 {
			return nil, errors.New("TLS file and PEM options are mutually exclusive")
		}
		return os.ReadFile(file)
	}
	ca, err := load(c.CAFile, c.CAPEM)
	if err != nil {
		return nil, ckexec.NewError(ckexec.ErrorKindClientValidation, ckexec.ExecutionStateNotSent, "could not read TLS CA", err)
	}
	if c.CAFile != "" || len(ca) != 0 {
		if t.RootCAs != nil {
			t.RootCAs = t.RootCAs.Clone()
		} else {
			t.RootCAs, err = x509.SystemCertPool()
			if err != nil {
				return nil, ckexec.NewError(ckexec.ErrorKindClientValidation, ckexec.ExecutionStateNotSent, "could not read system TLS roots", err)
			}
		}
		if !t.RootCAs.AppendCertsFromPEM(ca) {
			return nil, ckexec.NewError(ckexec.ErrorKindClientValidation, ckexec.ExecutionStateNotSent, "invalid TLS CA PEM", nil)
		}
	}
	cert, certErr := load(c.CertFile, c.CertPEM)
	key, keyErr := load(c.KeyFile, c.KeyPEM)
	if certErr != nil || keyErr != nil {
		return nil, ckexec.NewError(ckexec.ErrorKindClientValidation, ckexec.ExecutionStateNotSent, "could not read TLS client key pair", cmp.Or(certErr, keyErr))
	}
	if c.CertFile != "" || c.KeyFile != "" || len(cert)+len(key) != 0 {
		pair, err := tls.X509KeyPair(cert, key)
		if err != nil {
			return nil, ckexec.NewError(ckexec.ErrorKindClientValidation, ckexec.ExecutionStateNotSent, "invalid TLS client key pair", err)
		}
		t.Certificates = append(t.Certificates[:len(t.Certificates):len(t.Certificates)], pair)
	}
	return t, nil
}
