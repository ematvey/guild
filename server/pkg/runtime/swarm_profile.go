package runtime

import "context"

type swarmProfileKey struct{}

// WithSwarmProfile binds a trusted roster selection to a headless execution.
// Public run metadata cannot select a template's private profile.
func WithSwarmProfile(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, swarmProfileKey{}, id)
}

// ResolveRunProfile uses the instance's identity even if a global agent shares its slug.
func (s *Store) ResolveRunProfile(ctx context.Context, org, slug string) (*ProfileRow, error) {
	if id, ok := ctx.Value(swarmProfileKey{}).(string); ok {
		return s.GetProfile(ctx, org, id)
	}
	return s.GetProfileBySlug(ctx, org, slug)
}
