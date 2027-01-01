ALTER TABLE channel_tasks
    ADD COLUMN owner_user_id uuid REFERENCES users(id) ON DELETE SET NULL,
    ADD COLUMN reviewer_user_id uuid REFERENCES users(id) ON DELETE SET NULL;
