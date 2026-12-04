HubSpot exposes CRM, marketing email, audience lists, campaigns, workflows, and traffic analytics through an agentgateway OpenAPI MCP route. Configure that route with explicit upstream operations and a private caller credential. Store the caller credential and HubSpot private app token in the Integration settings.

Use CRM search and record reads to find IDs and inspect property history. Email details include the creator, publisher, visible sender, and audience configuration. Use the email's `primaryEmailCampaignId` to read its delivery events. Follow HubSpot's cursors for complete results.

The HubSpot app token controls upstream scopes. Guild's Integration grants and approval rules control which Members and Agents can use the tools.
