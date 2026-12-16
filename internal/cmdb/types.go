package cmdb

import (
	"fmt"
	"strings"

	"github.com/sriharip316/mariadb-ops-mcp/internal/envelope"
	"github.com/sriharip316/mariadb-ops-mcp/internal/guardrails"
)

// Deployment modes and live roles.
const (
	ModeStandalone     = "standalone"
	ModePrimaryReplica = "primary_replica"

	RoleStandalone = "STANDALONE"
	RolePrimary    = "PRIMARY"
	RoleReplica    = "REPLICA"
)

// Member represents an active MariaDB server row in a deployment.
type Member struct {
	Name string `json:"name"`
	FQDN string `json:"fqdn"`
	Port uint16 `json:"port"`
}

// ResolvedTarget holds the CMDB resolution result for a requested server.
type ResolvedTarget struct {
	ServerName     string
	FQDN           string
	Port           uint16
	DeploymentName string
	EnvTier        string
	DeploymentMode string
	ROEndpoint     *string
	Members        []Member
	Warnings       []string
}

// Validate enforces CMDB consistency rules (§2.2 step 3 & §2.3).
func (t *ResolvedTarget) Validate() error {
	if t.FQDN == "" || t.Port == 0 {
		return envelope.NewToolError(envelope.ErrCMDBDataError, "resolved CMDB server record has empty fqdn or invalid port", nil)
	}
	if t.DeploymentMode != ModeStandalone && t.DeploymentMode != ModePrimaryReplica {
		return envelope.NewToolError(envelope.ErrCMDBDataError, fmt.Sprintf("invalid deployment mode %q", t.DeploymentMode), nil)
	}
	if t.DeploymentMode == ModeStandalone {
		if len(t.Members) > 1 {
			return envelope.NewToolError(envelope.ErrCMDBDataError, fmt.Sprintf("standalone deployment %q has %d active members (expected <= 1)", t.DeploymentName, len(t.Members)), nil)
		}
		if t.ROEndpoint != nil && *t.ROEndpoint != "" {
			return envelope.NewToolError(envelope.ErrCMDBDataError, fmt.Sprintf("standalone deployment %q cannot specify ro_endpoint", t.DeploymentName), nil)
		}
	}
	if t.ROEndpoint != nil && *t.ROEndpoint != "" {
		if _, _, err := guardrails.ValidateEndpoint(*t.ROEndpoint); err != nil {
			return envelope.NewToolError(envelope.ErrCMDBDataError, fmt.Sprintf("invalid ro_endpoint in CMDB: %v", err), err)
		}
	}
	return nil
}

// Signature returns a canonical fingerprint of the resolved CMDB topology
// so cache refreshes can detect changes and close stale pools (§3).
func (t *ResolvedTarget) Signature() string {
	var b strings.Builder
	b.WriteString(t.FQDN)
	b.WriteByte(':')
	fmt.Fprintf(&b, "%d", t.Port)
	b.WriteByte('|')
	b.WriteString(t.DeploymentName)
	b.WriteByte('|')
	b.WriteString(t.EnvTier)
	b.WriteByte('|')
	b.WriteString(t.DeploymentMode)
	b.WriteByte('|')
	if t.ROEndpoint != nil {
		b.WriteString(*t.ROEndpoint)
	}
	for _, m := range t.Members {
		b.WriteByte('|')
		b.WriteString(m.Name)
		b.WriteByte('@')
		b.WriteString(m.FQDN)
		b.WriteByte(':')
		fmt.Fprintf(&b, "%d", m.Port)
	}
	return b.String()
}

// Clone returns a deep copy of ResolvedTarget.
func (t *ResolvedTarget) Clone() *ResolvedTarget {
	if t == nil {
		return nil
	}
	cp := *t
	if t.ROEndpoint != nil {
		ro := *t.ROEndpoint
		cp.ROEndpoint = &ro
	}
	if t.Members != nil {
		cp.Members = make([]Member, len(t.Members))
		copy(cp.Members, t.Members)
	}
	if t.Warnings != nil {
		cp.Warnings = make([]string, len(t.Warnings))
		copy(cp.Warnings, t.Warnings)
	}
	return &cp
}
