SearXNG supplies the `web_search` tool through Agent Gateway. Calls return numbered search results and source cards.

Configure a private Agent Gateway route to a SearXNG instance that allows JSON search results. Expose one read-only `web_search` tool, require a caller credential, and return numbered text and web source metadata in the MCP structured result. The route can accept the `query` and `count` arguments used by existing App functions.

Install SearXNG in Guild, set its MCP URL and caller token, and verify discovery before enabling it. An instance must have a configured MCP route before Guild can use it as the organization's search provider.
