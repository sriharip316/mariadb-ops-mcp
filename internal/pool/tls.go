package pool

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"os"

	"github.com/go-sql-driver/mysql"
)

const customTLSConfigName = "mariadb-ops-custom"

// ConfigureTLS sets up go-sql-driver/mysql TLS configuration from MARIADB_TLS_CA_FILE and MARIADB_TLS_MODE (§3, §7.1).
func ConfigureTLS(caFile, tlsMode string) (string, error) {
	if caFile != "" {
		pemData, err := os.ReadFile(caFile)
		if err != nil {
			return "", fmt.Errorf("read MARIADB_TLS_CA_FILE %q: %w", caFile, err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pemData) {
			return "", fmt.Errorf("parse CA certificates from %q: no valid certificates found", caFile)
		}
		cfg := &tls.Config{
			RootCAs:    pool,
			MinVersion: tls.VersionTLS12,
		}
		if tlsMode == "verify-ca" {
			// Verify chain against RootCAs without enforcing hostname SAN match.
			cfg.InsecureSkipVerify = true
			cfg.VerifyConnection = func(cs tls.ConnectionState) error {
				opts := x509.VerifyOptions{
					Roots:         pool,
					Intermediates: x509.NewCertPool(),
				}
				for _, cert := range cs.PeerCertificates[1:] {
					opts.Intermediates.AddCert(cert)
				}
				_, err := cs.PeerCertificates[0].Verify(opts)
				return err
			}
		}
		if err := mysql.RegisterTLSConfig(customTLSConfigName, cfg); err != nil {
			return "", fmt.Errorf("register custom TLS config: %w", err)
		}
		return customTLSConfigName, nil
	}

	switch tlsMode {
	case "", "preferred":
		return "preferred", nil
	case "required", "skip-verify":
		return "skip-verify", nil
	case "verify-ca", "verify-full":
		return "true", nil
	case "disable":
		return "false", nil
	default:
		return "", fmt.Errorf("unsupported MARIADB_TLS_MODE %q", tlsMode)
	}
}
