# Firecrawl

Firecrawl MCP provides public web search, page scraping, and site link discovery. It supplies Guild's `web_search` and `web_fetch` traits using the server's native tool schemas.

Configure an internal Firecrawl MCP endpoint in agentgateway. Expose `firecrawl_search`, `firecrawl_scrape`, and `firecrawl_map` on that route. Use request guardrails to allow query and limit for search, public URL and content format options for scrape, and public URL and link discovery options for map. Configure the Firecrawl API URL and any API credential on the MCP deployment.
