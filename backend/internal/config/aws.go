package config

import (
	"errors"
	"fmt"
	"time"
)

const relayMaxTTL = 5 * time.Minute

// The STS limits on the duration of a role session.
const (
	minSessionDuration = 15 * time.Minute
	maxSessionDuration = 12 * time.Hour
)

// AWS is the region and the roles (docs/architecture.zh.md §5.7, §9.2).
type AWS struct {
	// Region holds every AgentCore resource. One account, one region.
	Region string `yaml:"region"`
	// DataPlaneRoleARN is assumed per principal with AssumeRoleWithWebIdentity
	// and a relay token for sts.amazonaws.com. It has the AgentCore data
	// plane permissions; the pod role does not.
	DataPlaneRoleARN string `yaml:"data_plane_role_arn"`
	// MaintenanceRoleARN is assumed by the reaper. It can only look up and
	// stop sessions.
	MaintenanceRoleARN string `yaml:"maintenance_role_arn"`
	// CredentialMode is "web_identity" (default: the relay token is exchanged
	// at STS, so AWS itself verifies the identity) or "assume_role" (the
	// fallback of §5.7: the pod role calls AssumeRole and passes the tags and
	// the source identity itself; AWS then trusts what the pod states).
	// "ambient" uses the process credentials unchanged and is for local
	// development only: AWS sees no caller identity.
	CredentialMode string `yaml:"credential_mode"`
	// SessionDuration of the assumed role session. Default and minimum 15m,
	// at most 12h (the role's own maximum also applies). A session is reused
	// for at most 15 minutes whatever its duration, so a longer one only
	// lets a call that is already running finish.
	SessionDuration Duration `yaml:"session_duration"`
	// Endpoint overrides the AgentCore data plane endpoint, for tests.
	Endpoint string `yaml:"endpoint"`
}

// Credential modes.
const (
	CredentialWebIdentity = "web_identity"
	CredentialAssumeRole  = "assume_role"
	CredentialAmbient     = "ambient"
)

func (a *AWS) validate() error {
	var errs []error

	if a.Region == "" {
		errs = append(errs, errors.New("aws.region is required"))
	}

	switch a.CredentialMode {
	case "", CredentialWebIdentity, CredentialAssumeRole:
		if a.DataPlaneRoleARN == "" {
			errs = append(errs, errors.New("aws.data_plane_role_arn is required"))
		}
	case CredentialAmbient:
	default:
		errs = append(errs, errors.New("aws.credential_mode: web_identity, assume_role or ambient"))
	}

	if d := a.SessionDuration.D(); d != 0 && (d < minSessionDuration || d > maxSessionDuration) {
		errs = append(errs, fmt.Errorf(
			"aws.session_duration: between %s and %s", minSessionDuration, maxSessionDuration))
	}

	return errors.Join(errs...)
}
