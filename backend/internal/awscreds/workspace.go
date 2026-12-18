package awscreds

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsmiddleware "github.com/aws/aws-sdk-go-v2/aws/middleware"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	ststypes "github.com/aws/aws-sdk-go-v2/service/sts/types"

	"github.com/aws300/agentbox/backend/internal/config"
	"github.com/aws300/agentbox/backend/internal/core"
)

// The credentials of a mounted workspace (docs/architecture.zh.md §6.1).
//
// They are a session of the environment's mount role, narrowed by a session
// policy to one access point of one file system, and they are handed to the
// box that mounts it. Whatever the role itself allows, such a session can
// open that access point only: the isolation between two projects is this
// policy, checked by AWS, not anything inside a box.
//
// How the role is assumed follows aws.credential_mode, like every other
// session:
//
//   - web_identity: sts:AssumeRoleWithWebIdentity with the relay's
//     background token (sub "background"). The mount role trusts the relay
//     issuer for that subject. Up to the role's MaxSessionDuration.
//   - assume_role: the pod role calls sts:AssumeRole. A role assumed from a
//     role gets one hour at most.
//   - ambient: the process's credentials call sts:AssumeRole. Local
//     development and the live tests.
//
// The background token is used for the first credentials too, not the
// caller's: they are replaced for the life of the box, long after the
// caller's token has expired, and a role with one trust rule is easier to
// read than one with two. Who the box belongs to is in the source identity.
//
// Nothing is cached: every box gets a session of its own, and a session is
// asked for only when a box is created or its credentials are about to
// expire.

// chainedMax is the longest session of a role assumed from another role.
const chainedMax = time.Hour

// ActionMountRole is the action of the audit record of a mount session.
const ActionMountRole core.Action = "aws:assume_mount_role"

// workspacePolicy is the session policy: the mount session without a
// condition (measured: CreateMountSession does not carry the access point),
// and the client actions, through a mount target or through EFS Endpoints,
// for the one access point. Never ClientRootAccess.
func workspacePolicy(m core.WorkspaceMount) (string, error) {
	doc := map[string]any{
		"Version": "2012-10-17",
		"Statement": []any{
			map[string]any{
				"Sid":      "MountSession",
				"Effect":   "Allow",
				"Action":   "elasticfilesystem:CreateMountSession",
				"Resource": m.FileSystemARN,
			},
			map[string]any{
				"Sid":    "OneAccessPoint",
				"Effect": "Allow",
				"Action": []string{
					"elasticfilesystem:ClientMount", "elasticfilesystem:ClientWrite",
					"elasticfilesystem-endpoint:ClientMount", "elasticfilesystem-endpoint:ClientWrite",
				},
				"Resource": m.FileSystemARN,
				"Condition": map[string]any{
					"ArnEquals": map[string]string{"elasticfilesystem:AccessPointArn": m.AccessPointARN},
				},
			},
		},
	}

	raw, err := json.Marshal(doc)
	if err != nil {
		return "", fmt.Errorf("awscreds: session policy: %w", err)
	}

	return string(raw), nil
}

func checkMount(m core.WorkspaceMount) error {
	switch {
	case !strings.HasPrefix(m.RoleARN, "arn:") || !strings.Contains(m.RoleARN, ":role/"):
		return errors.New("awscreds: workspace: no mount role")
	case !strings.Contains(m.FileSystemARN, ":file-system/fs-"):
		return errors.New("awscreds: workspace: no file system")
	case !strings.Contains(m.AccessPointARN, ":access-point/fsap-"):
		return errors.New("awscreds: workspace: no access point")
	}

	return nil
}

// mountSourceIdentity marks a mount session and names the owner of the box:
// its digest part equals the one in the owner's own source identity.
func mountSourceIdentity(ownerKey string) string { return "ws_" + ownerDigest(ownerKey) }

// mountSessionName is opaque, and differs per access point so that CloudTrail
// tells the sessions of one owner apart.
func mountSessionName(sourceIdentity, accessPointARN string) string {
	sum := sha256.Sum256([]byte("agentbox/awscreds/mount-session\x00" + sourceIdentity + "\x00" + accessPointARN))

	return "agentbox-ws-" + hex.EncodeToString(sum[:16])
}

// Workspace implements core.AWSSessions.
func (s *Sessions) Workspace(ctx context.Context, ownerKey string, m core.WorkspaceMount) (aws.Credentials, error) {
	if ownerKey == "" {
		return aws.Credentials{}, core.Internal(errors.New("awscreds: workspace needs an owner key"))
	}

	err := checkMount(m)
	if err != nil {
		return aws.Credentials{}, core.Internal(err)
	}

	policy, err := workspacePolicy(m)
	if err != nil {
		return aws.Credentials{}, core.Internal(err)
	}

	duration := max(m.Duration, minSessionDuration)
	if s.mode != config.CredentialWebIdentity {
		duration = min(duration, chainedMax)
	}

	ctx, cancel := context.WithTimeout(ctx, exchangeTimeout)
	defer cancel()

	sourceIdentity := mountSourceIdentity(ownerKey)
	name := mountSessionName(sourceIdentity, m.AccessPointARN)
	seconds := aws.Int32(int32(duration / time.Second)) //nolint:gosec // at most 12h

	var (
		out       *ststypes.Credentials
		requestID string
	)

	if s.mode == config.CredentialWebIdentity {
		out, requestID, err = s.mountWebIdentity(ctx, m.RoleARN, name, sourceIdentity, policy, seconds)
	} else {
		out, requestID, err = s.mountAssumeRole(ctx, m.RoleARN, name, sourceIdentity, policy, seconds)
	}

	now := s.now()

	var creds aws.Credentials

	if err == nil {
		creds, err = complete(out, now)
	}

	// The role and the outcome only: never the policy, the access point's
	// credentials or anything of them.
	ev := core.AuditEvent{
		Time:           now,
		RequestID:      core.RequestID(ctx),
		OwnerKey:       ownerKey,
		Background:     true,
		Action:         ActionMountRole,
		Resource:       core.Resource{Type: ResourceRole, ID: m.RoleARN},
		Outcome:        core.OutcomeOK,
		AWSTarget:      m.RoleARN,
		SourceIdentity: sourceIdentity,
		AWSRequestID:   requestID,
	}
	if err != nil {
		ev.Outcome, ev.Reason = core.OutcomeError, reason(err)
	}

	s.auditor.Record(ctx, ev)

	if err != nil {
		if _, ok := errors.AsType[*core.Error](err); ok {
			return aws.Credentials{}, err
		}

		return aws.Credentials{}, core.Unavailable("workspace credentials are unavailable", time.Second, err)
	}

	return creds, nil
}

// complete converts the STS credentials as they are: the box holds them
// until the real expiry, there is no cache to keep a margin for.
func complete(out *ststypes.Credentials, now time.Time) (aws.Credentials, error) {
	if out == nil || out.AccessKeyId == nil || out.SecretAccessKey == nil || out.SessionToken == nil ||
		out.Expiration == nil || !out.Expiration.After(now) {
		return aws.Credentials{}, errors.New("awscreds: STS returned incomplete credentials")
	}

	return aws.Credentials{
		AccessKeyID:     *out.AccessKeyId,
		SecretAccessKey: *out.SecretAccessKey,
		SessionToken:    *out.SessionToken,
		Source:          credentialSource,
		CanExpire:       true,
		Expires:         *out.Expiration,
	}, nil
}

func (s *Sessions) mountWebIdentity(
	ctx context.Context, role, name, sourceIdentity, policy string, seconds *int32,
) (*ststypes.Credentials, string, error) {
	token, _, err := s.tokens.BackgroundSTSToken(ctx, sourceIdentity)
	if err != nil {
		return nil, "", err
	}

	out, err := s.sts.AssumeRoleWithWebIdentity(ctx, &sts.AssumeRoleWithWebIdentityInput{
		RoleArn:          aws.String(role),
		RoleSessionName:  aws.String(name),
		WebIdentityToken: aws.String(token),
		DurationSeconds:  seconds,
		Policy:           aws.String(policy),
	})
	if err != nil {
		return nil, requestIDOf(err), fmt.Errorf("sts:AssumeRoleWithWebIdentity: %w", err)
	}

	id, _ := awsmiddleware.GetRequestIDMetadata(out.ResultMetadata)

	return out.Credentials, id, nil
}

func (s *Sessions) mountAssumeRole(
	ctx context.Context, role, name, sourceIdentity, policy string, seconds *int32,
) (*ststypes.Credentials, string, error) {
	client := s.sts

	in := &sts.AssumeRoleInput{
		RoleArn:         aws.String(role),
		RoleSessionName: aws.String(name),
		DurationSeconds: seconds,
		Policy:          aws.String(policy),
	}

	if s.mode == config.CredentialAmbient {
		// The process's own credentials state no identity anywhere else
		// either; a source identity would need a permission a developer's
		// role rarely has.
		if client == nil {
			client = sts.NewFromConfig(s.ambient.Copy())
		}
	} else {
		in.SourceIdentity = aws.String(sourceIdentity)
	}

	out, err := client.AssumeRole(ctx, in)
	if err != nil {
		return nil, requestIDOf(err), fmt.Errorf("sts:AssumeRole: %w", err)
	}

	id, _ := awsmiddleware.GetRequestIDMetadata(out.ResultMetadata)

	return out.Credentials, id, nil
}
