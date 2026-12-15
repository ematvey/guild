package runtime

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"guild.dev/server/pkg/substrate"
	"guild.dev/server/pkg/threads"
)

// ActorAuthenticator verifies Substrate ES256 ActorJWTs (aud: "guild-control")
// and binds them to active, non-revoked rows in PostgreSQL actor_bindings.
// It satisfies threads.ActorAuthenticator for hosted-files and internal Guild MCP routes.
type ActorAuthenticator struct {
	verifier *substrate.ActorJWTVerifier
	store    *Store
}

var _ threads.ActorAuthenticator = (*ActorAuthenticator)(nil)

// NewActorAuthenticator constructs an ActorAuthenticator backed by a fail-closed
// Substrate ActorJWTVerifier and the runtime Store.
func NewActorAuthenticator(verifier *substrate.ActorJWTVerifier, store *Store) *ActorAuthenticator {
	return &ActorAuthenticator{
		verifier: verifier,
		store:    store,
	}
}

// ResolveActorBinding verifies the Bearer ActorJWT, enforces audience and subject
// invariants (strictly rejecting worker-for-actor/ tokens), and returns the active
// actor_bindings row alongside verified JWT claims.
func (a *ActorAuthenticator) ResolveActorBinding(
	ctx context.Context,
	audience, authHeader string,
) (*ActorBindingRow, *substrate.ActorJWTClaims, error) {
	if a == nil || a.verifier == nil || a.store == nil {
		return nil, nil, errors.New("actor authenticator is not configured")
	}
	rawToken, err := substrate.ExtractBearerToken(authHeader)
	if err != nil {
		return nil, nil, err
	}
	claims, err := a.verifier.Verify(ctx, rawToken)
	if err != nil {
		return nil, nil, err
	}
	if reqAud := strings.TrimSpace(audience); reqAud != "" && !slices.Contains(claims.Audiences, reqAud) {
		return nil, nil, fmt.Errorf("actor JWT audience %v does not include required %q", claims.Audiences, reqAud)
	}

	binding, err := a.store.GetActiveByUID(ctx, claims.ActorUID)
	if err != nil {
		return nil, nil, err
	}
	if binding == nil || binding.RevokedAt != nil {
		return nil, nil, errors.New("actor binding not found or revoked")
	}
	if binding.Atespace != claims.Atespace || binding.ActorName != claims.ActorName {
		return nil, nil, fmt.Errorf(
			"actor binding mismatch for UID %s: token=%s/%s binding=%s/%s",
			claims.ActorUID, claims.Atespace, claims.ActorName, binding.Atespace, binding.ActorName,
		)
	}

	_ = a.store.TouchActorBinding(ctx, binding.ActorUID)
	return binding, claims, nil
}

// ResolveAgentIdentity implements threads.ActorAuthenticator by validating the
// Substrate ES256 ActorJWT and mapping the active actor_bindings row into threads.ActorIdentity.
func (a *ActorAuthenticator) ResolveAgentIdentity(
	ctx context.Context,
	audience, authHeader string,
) (*threads.ActorIdentity, error) {
	binding, claims, err := a.ResolveActorBinding(ctx, audience, authHeader)
	if err != nil {
		return nil, err
	}
	sessionID := binding.ActorUID
	if binding.ChatID != nil && strings.TrimSpace(*binding.ChatID) != "" {
		sessionID = strings.TrimSpace(*binding.ChatID)
	}
	return &threads.ActorIdentity{
		Namespace: claims.Atespace,
		Name:      claims.ActorName,
		SessionID: sessionID,
	}, nil
}
