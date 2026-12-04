# Slack

Slack MCP lists channels, reads channel history, and searches workspace users under the configured Slack bot identity. Posting is available when the deployment exposes `conversations_add_message` and Guild grants write access.

Configure the bot credential and enabled tools on the MCP deployment. Route the internal endpoint through agentgateway and configure the route's caller token as the Guild Integration credential.
