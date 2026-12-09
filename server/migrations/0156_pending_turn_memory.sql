CREATE INDEX turn_commands_pending_memory
    ON turn_commands (position)
    WHERE status = 'completed' AND payload ? 'pending_memory';
