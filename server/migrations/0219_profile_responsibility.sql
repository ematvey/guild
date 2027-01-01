ALTER TABLE profiles ADD COLUMN sponsor_id uuid REFERENCES users(id) ON DELETE SET NULL;

-- History follows the note's lifetime. Removing the note also removes its old contents.
CREATE TABLE agent_memory_revisions (
    revision bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    file_id uuid NOT NULL REFERENCES agent_memory_files(id) ON DELETE CASCADE,
    title text NOT NULL,
    content text NOT NULL,
    updated_by text NOT NULL,
    updated_at timestamptz NOT NULL
);
CREATE INDEX agent_memory_revision_lookup ON agent_memory_revisions (file_id, revision DESC);

CREATE FUNCTION remember_agent_memory_revision() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    INSERT INTO agent_memory_revisions(file_id,title,content,updated_by,updated_at)
    VALUES (OLD.id,OLD.title,OLD.content,OLD.updated_by,OLD.updated_at);
    RETURN NEW;
END;
$$;

CREATE TRIGGER agent_memory_revision AFTER UPDATE ON agent_memory_files
    FOR EACH ROW WHEN ((OLD.content, OLD.title) IS DISTINCT FROM (NEW.content, NEW.title))
    EXECUTE FUNCTION remember_agent_memory_revision();
