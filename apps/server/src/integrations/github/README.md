GitHub tools use an agentgateway OpenAPI MCP route. Configure the route's upstream GitHub REST origin and operations, then store the caller credential and repository access token in Guild. Use a separate route for a GitHub Enterprise installation.

Tools return GitHub's response formats. The issues list can include pull requests, which carry a `pull_request` field. File responses carry their content encoding. Issue creation is subject to Guild's Integration grants and approval rules.

Repository-backed Plugin Catalogs read raw files with the GitHub token and the configured Catalog API URL.
