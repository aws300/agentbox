package browser

import (
	"context"
	"fmt"
	"time"

	"github.com/aws300/agentbox/backend/internal/core"
)

// Profiles hold the cookies and local storage of a browser between sessions.
// A profile name is valid within one owner key only. AgentCore profile names
// are unique in the AWS account and its profile identifiers are assigned by
// AWS, so agentbox derives the AWS profile name from (owner key, name) and
// looks the identifier up by that name with the owner's own session. Two
// principals that use the same profile name therefore reach two different
// AWS profiles, and no request can name the profile of another principal.
//
// Creating and listing profiles are control plane calls
// (bedrock-agentcore-control), so the data plane role of the principal's
// session must allow bedrock-agentcore:CreateBrowserProfile and
// ListBrowserProfiles besides SaveBrowserSessionProfile and
// StartBrowserSession. Measured 2026-12-16 in us-west-2 (architecture §12
// item 21): the name filter of ListBrowserProfiles is an exact match, a
// second profile of the same name is a ConflictException, a repeat with the
// same client token returns the same identifier, and a session started from
// a saved profile has its cookies. The calls were made with an administrator
// role; the minimal policy has not been tested in isolation.

// profileName is the AWS name of an owner's profile: letters, digits and
// underscores, 48 characters, which is the longest name a profile identifier
// can carry.
func profileName(ownerKey, name string) string {
	return "abp_" + digest("agentbox/browser/profile/v1", ownerKey, name)[:44]
}

// profileID returns the AWS identifier of the owner's profile. With create a
// missing profile is created empty; without, it is NotFound.
func (s *Service) profileID(ctx context.Context, client AgentCore, ownerKey, name string, create bool) (string, error) {
	awsName := profileName(ownerKey, name)

	for range 2 {
		id, found, err := client.FindProfile(ctx, awsName)
		if err != nil {
			return "", core.Unavailable("the browser profile could not be looked up; retry", 5*time.Second, err)
		}

		if found {
			return id, nil
		}

		if !create {
			return "", core.NotFound("browser profile")
		}

		id, err = client.CreateProfile(ctx, awsName, newClientToken())
		if err == nil && id != "" {
			return id, nil
		}

		if kindOf(err) != ErrorConflict {
			return "", core.Unavailable("the browser profile could not be created; retry", 5*time.Second, err)
		}
		// Created concurrently: look it up again.
	}

	return "", core.Unavailable("the browser profile could not be created; retry", 5*time.Second, nil)
}

// saveProfile saves the session of a ready browser under the caller's
// profile name. The caller has checked browser:profile.
func (s *Service) saveProfile(ctx context.Context, p *core.Principal, client AgentCore, rec *core.Record, name string) error {
	err := s.requireReady(rec)
	if err != nil {
		return err
	}

	callCtx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()

	id, err := s.profileID(callCtx, client, rec.OwnerKey, name, true)
	if err != nil {
		return err
	}

	err = client.SaveProfile(callCtx, rec.Downstream[dsBrowser], rec.Downstream[dsSessionID], id, newClientToken())
	s.auditAWS(ctx, p, core.ActionBrowserProfile, rec, "save_profile", "", err)

	if err != nil {
		return core.Unavailable("the browser profile could not be saved; the browser was not stopped", 5*time.Second,
			fmt.Errorf("save browser session profile: %w", err))
	}

	return nil
}
