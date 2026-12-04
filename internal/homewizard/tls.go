// Package homewizard talks to the local API v2 of a HomeWizard P1 Meter.
package homewizard

import (
	"crypto/tls"
	"crypto/x509"
	_ "embed"
	"errors"
	"fmt"
	"os"
	"strings"
)

// homewizardCA is the "Appliance Access CA" that signs the device certificates
// of HomeWizard Energy devices (valid until 2031-12-16).
//
//go:embed homewizard-ca.pem
var homewizardCA []byte

// TLSOptions controls how the device certificate is verified.
type TLSOptions struct {
	// CAFile overrides the embedded HomeWizard CA (PEM).
	CAFile string
	// Serial is the expected serial number of the device (e.g. 5c2fafaabbcc).
	// When set, the certificate common name must be appliance/<type>/<serial>.
	// When empty, any certificate signed by the HomeWizard CA is accepted.
	Serial string
	// OnPeer is called with the common name of the verified device certificate.
	OnPeer func(commonName string)
}

// NewTLSConfig returns a TLS config that validates the device certificate against
// the HomeWizard CA and (optionally) the device serial.
//
// The device certificates carry their identity in the subject common name
// (appliance/p1dongle/<serial>) and not in a SAN, and Go no longer matches host
// names against the common name. Verification is therefore done in
// VerifyConnection instead of the default host name check.
func NewTLSConfig(opts TLSOptions) (*tls.Config, error) {
	pemData := homewizardCA
	if opts.CAFile != "" {
		b, err := os.ReadFile(opts.CAFile)
		if err != nil {
			return nil, fmt.Errorf("read CA file: %w", err)
		}
		pemData = b
	}

	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(pemData) {
		return nil, errors.New("no CA certificates found")
	}

	serial := strings.ToLower(strings.TrimSpace(opts.Serial))

	return &tls.Config{
		MinVersion: tls.VersionTLS12,
		// The default verification is replaced (not skipped) by VerifyConnection.
		InsecureSkipVerify: true, //nolint:gosec // see VerifyConnection
		VerifyConnection: func(cs tls.ConnectionState) error {
			return verifyPeer(cs.PeerCertificates, roots, serial, opts.OnPeer)
		},
	}, nil
}

func verifyPeer(certs []*x509.Certificate, roots *x509.CertPool, serial string, onPeer func(string)) error {
	if len(certs) == 0 {
		return errors.New("device presented no certificate")
	}

	intermediates := x509.NewCertPool()
	for _, c := range certs[1:] {
		intermediates.AddCert(c)
	}

	leaf := certs[0]
	if _, err := leaf.Verify(x509.VerifyOptions{
		Roots:         roots,
		Intermediates: intermediates,
		KeyUsages:     []x509.ExtKeyUsage{x509.ExtKeyUsageAny},
	}); err != nil {
		return fmt.Errorf("device certificate not signed by HomeWizard CA: %w", err)
	}

	cn := leaf.Subject.CommonName
	parts := strings.Split(cn, "/")
	if len(parts) != 3 || parts[0] != "appliance" {
		return fmt.Errorf("unexpected device certificate common name %q", cn)
	}

	if serial != "" && !strings.EqualFold(parts[2], serial) {
		return fmt.Errorf("device serial mismatch: certificate is %q, expected serial %q", cn, serial)
	}

	if onPeer != nil {
		onPeer(cn)
	}

	return nil
}
