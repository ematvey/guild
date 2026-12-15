ALTER TABLE attachments ADD COLUMN hosted_command_id uuid REFERENCES turn_commands(id) ON DELETE SET NULL;
CREATE INDEX attachments_hosted_command_id ON attachments(hosted_command_id) WHERE hosted_command_id IS NOT NULL;
