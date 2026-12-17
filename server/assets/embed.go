package assets

import _ "embed"

// IntegrationsCatalogJSON is the embedded MCP integrations catalog imported
// from public remote/containerized catalog definitions (excluding third-party
// cloud proxies) plus built-in self-hosted definitions.
//
//go:embed integrations-catalog.json
var IntegrationsCatalogJSON []byte

//go:embed exec_policy_base.rules
var ExecPolicyBaseRules string
