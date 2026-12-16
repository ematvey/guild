package substrate

import (
	"errors"
	"fmt"
	"net"
	"strings"

	ateapipb "go.ate.dev/substrate/api/ateapi/v1"
	"google.golang.org/protobuf/proto"
)

// BuildDefaultGuildEgressPolicy constructs the singleton "default" Substrate
// EgressPolicy attached to every Guild Actor before ResumeActor.
//
// It generates two baseline cleartext HttpRule entries with Substrate
// replace_headers ActorJWT injection (Authorization -> Bearer <ES256 ActorJWT>,
// expiration_seconds: 300):
//   - guildGatewayHost:guildGatewayPort with aud: ["guild-gateway"]
//   - guildServerHost:guildServerPort with aud: ["guild-control"] (when host is non-empty)
//
// Any extraRules (such as Profile-scoped HTTPS MITM or TLS passthrough rules)
// are cloned and appended after the baseline rules.
func BuildDefaultGuildEgressPolicy(
	atespace string,
	guildGatewayHost string,
	guildGatewayPort int32,
	guildServerHost string,
	guildServerPort int32,
	extraRules []*ateapipb.EgressRule,
) (*ateapipb.EgressPolicy, error) {
	if err := ValidateDNSLabel(atespace); err != nil {
		return nil, fmt.Errorf("atespace: %w", err)
	}

	gwHost := normalizeHostname(guildGatewayHost)
	if gwHost == "" {
		return nil, errors.New("guildGatewayHost is required")
	}
	if guildGatewayPort < 1 || guildGatewayPort > 65535 {
		return nil, fmt.Errorf("invalid guildGatewayPort %d", guildGatewayPort)
	}

	rules := make([]*ateapipb.EgressRule, 0, 2+len(extraRules))
	rules = append(rules, newActorJWTHttpRule(gwHost, guildGatewayPort, AudienceGuildGateway, DefaultActorJWTExpirationSeconds))

	srvHost := normalizeHostname(guildServerHost)
	if srvHost != "" {
		if guildServerPort < 1 || guildServerPort > 65535 {
			return nil, fmt.Errorf("invalid guildServerPort %d", guildServerPort)
		}
		if srvHost == gwHost && guildServerPort == guildGatewayPort {
			return nil, fmt.Errorf("guildGateway and guildServer egress rules cannot collide on %s:%d", srvHost, guildServerPort)
		}
		rules = append(rules, newActorJWTHttpRule(srvHost, guildServerPort, AudienceGuildControl, DefaultActorJWTExpirationSeconds))
	}

	for _, r := range extraRules {
		if r == nil {
			continue
		}
		rules = append(rules, proto.Clone(r).(*ateapipb.EgressRule))
	}

	return &ateapipb.EgressPolicy{
		Metadata: &ateapipb.ResourceMetadata{
			Atespace: atespace,
			Name:     DefaultEgressPolicyName,
		},
		Rules: rules,
	}, nil
}

func newActorJWTHttpRule(host string, port int32, audience string, expirationSeconds int64) *ateapipb.EgressRule {
	return &ateapipb.EgressRule{
		Http: &ateapipb.HttpRule{
			Hostnames: []string{host},
			Ports:     &ateapipb.Ports{Numbers: []int32{port}},
			Effects: &ateapipb.HttpRuleEffects{
				ReplaceHeaders: []*ateapipb.CredentialHeader{
					{
						Header: "Authorization",
						Prefix: "Bearer ",
						ActorJwt: &ateapipb.ActorJwtSource{
							Audiences:         []string{audience},
							ExpirationSeconds: expirationSeconds,
						},
					},
				},
			},
		},
	}
}

// NewHTTPSRule constructs an L7 HTTPS MITM egress rule for Profile external allowlists.
// Ports default to 443 when omitted.
func NewHTTPSRule(hostnames []string, ports ...int32) *ateapipb.EgressRule {
	normalized := normalizeHostnames(hostnames)
	var p *ateapipb.Ports
	if len(ports) > 0 {
		p = &ateapipb.Ports{Numbers: append([]int32(nil), ports...)}
	}
	return &ateapipb.EgressRule{
		Https: &ateapipb.HttpsRule{
			Hostnames: normalized,
			Ports:     p,
		},
	}
}

// NewTLSPassthroughRule constructs an L4 SNI-allowlisted TLS passthrough egress rule.
// Ports default to 443 when omitted.
func NewTLSPassthroughRule(hostnames []string, ports ...int32) *ateapipb.EgressRule {
	normalized := normalizeHostnames(hostnames)
	if len(ports) == 0 {
		ports = []int32{443}
	}
	return &ateapipb.EgressRule{
		TlsPassthrough: &ateapipb.TlsPassthroughRule{
			Hostnames: normalized,
			Ports:     &ateapipb.Ports{Numbers: append([]int32(nil), ports...)},
		},
	}
}

func normalizeHostname(h string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(h)), ".")
}

func normalizeHostnames(hs []string) []string {
	out := make([]string, 0, len(hs))
	for _, h := range hs {
		if nh := normalizeHostname(h); nh != "" {
			out = append(out, nh)
		}
	}
	return out
}

// BuildSandboxEgressPolicy permits only explicitly allowlisted external HTTPS or TLS destinations.
func BuildSandboxEgressPolicy(atespace string, extraRules []*ateapipb.EgressRule) (*ateapipb.EgressPolicy, error) {
	if err := ValidateDNSLabel(atespace); err != nil {
		return nil, fmt.Errorf("atespace: %w", err)
	}
	policy := &ateapipb.EgressPolicy{
		Metadata: &ateapipb.ResourceMetadata{Atespace: atespace, Name: DefaultEgressPolicyName},
	}
	for i, rule := range extraRules {
		if rule == nil {
			continue
		}
		var hosts []string
		switch {
		case rule.Http != nil:
			return nil, fmt.Errorf("sandbox egress rule %d allows cleartext HTTP", i)
		case rule.Https != nil && rule.TlsPassthrough == nil && rule.Https.Effects == nil:
			hosts = rule.Https.Hostnames
		case rule.TlsPassthrough != nil && rule.Https == nil:
			hosts = rule.TlsPassthrough.Hostnames
		default:
			return nil, fmt.Errorf("sandbox egress rule %d requires HTTPS without effects or TLS passthrough", i)
		}
		if len(hosts) == 0 {
			return nil, fmt.Errorf("sandbox egress rule %d requires external hostnames", i)
		}
		for _, host := range hosts {
			if err := validateSandboxEgressHostname(host); err != nil {
				return nil, fmt.Errorf("sandbox egress rule %d: %w", i, err)
			}
		}
		cloned := proto.Clone(rule).(*ateapipb.EgressRule)
		if cloned.Https != nil {
			cloned.Https.Hostnames = normalizeHostnames(hosts)
		} else {
			cloned.TlsPassthrough.Hostnames = normalizeHostnames(hosts)
		}
		policy.Rules = append(policy.Rules, cloned)
	}
	return policy, nil
}

func validateSandboxEgressHostname(host string) error {
	domain := strings.TrimPrefix(normalizeHostname(host), "*.")
	labels := strings.Split(domain, ".")
	if len(labels) < 2 || net.ParseIP(domain) != nil ||
		strings.HasSuffix(domain, ".localhost") || strings.Contains("."+domain+".", ".svc.") {
		return fmt.Errorf("expected an external hostname, got %q", host)
	}
	for _, label := range labels {
		if label == "guild-gateway" || label == "guild-server" || ValidateDNSLabel(label) != nil {
			return fmt.Errorf("invalid sandbox egress hostname %q", host)
		}
	}
	return nil
}
