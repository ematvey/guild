-- Profile changes are administrative. Schedule changes stay with their owner.
CREATE TABLE responsibility_changes (
  revision bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  profile_id uuid NOT NULL REFERENCES profiles(id) ON DELETE CASCADE,
  owner_id uuid REFERENCES users(id) ON DELETE CASCADE,
  changed_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  summary text NOT NULL
);
CREATE INDEX responsibility_changes_profile ON responsibility_changes(profile_id,revision DESC);

CREATE FUNCTION record_profile_responsibility() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE changes text[];
BEGIN
  IF NEW.sponsor_id IS DISTINCT FROM OLD.sponsor_id THEN
    changes := array_append(changes, CASE WHEN NEW.sponsor_id IS NULL THEN 'Sponsor removed' ELSE 'Sponsor assigned' END);
  END IF;
  IF NEW.allowed_teams IS DISTINCT FROM OLD.allowed_teams THEN
    changes := array_append(changes, 'Teams · ' || COALESCE(NULLIF(array_to_string(NEW.allowed_teams, ', '), ''), 'All teams'));
  END IF;
  IF NEW.available_in_work IS DISTINCT FROM OLD.available_in_work THEN
    changes := array_append(changes, CASE WHEN NEW.available_in_work THEN 'Available in Work' ELSE 'Hidden from Work' END);
  END IF;
  IF NEW.mcp_policy IS DISTINCT FROM OLD.mcp_policy OR NEW.egress_profile IS DISTINCT FROM OLD.egress_profile
      OR NEW.subagent_policy IS DISTINCT FROM OLD.subagent_policy OR NEW.can_invoke IS DISTINCT FROM OLD.can_invoke
      OR NEW.default_space_ids IS DISTINCT FROM OLD.default_space_ids THEN
    changes := array_append(changes, 'Permissions changed');
  END IF;
  IF NEW.system_prompt IS DISTINCT FROM OLD.system_prompt THEN
    changes := array_append(changes, 'Standing instructions changed');
  END IF;
  IF changes IS NOT NULL THEN
    INSERT INTO responsibility_changes(profile_id,summary) VALUES (NEW.id,array_to_string(changes,' · '));
  END IF;
  RETURN NULL;
END $$;
CREATE TRIGGER profile_responsibility_log AFTER UPDATE ON profiles FOR EACH ROW EXECUTE FUNCTION record_profile_responsibility();

CREATE FUNCTION record_schedule_responsibility() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF TG_OP = 'UPDATE' AND ROW(NEW.profile_id,NEW.enabled,NEW.schedule,NEW.timezone,NEW.name,NEW.owner_user_id)
    IS NOT DISTINCT FROM ROW(OLD.profile_id,OLD.enabled,OLD.schedule,OLD.timezone,OLD.name,OLD.owner_user_id) THEN
    RETURN NULL;
  END IF;
  IF TG_OP <> 'INSERT' AND OLD.owner_user_id IS NOT NULL AND
      (TG_OP = 'DELETE' OR OLD.profile_id IS DISTINCT FROM NEW.profile_id OR OLD.owner_user_id IS DISTINCT FROM NEW.owner_user_id) THEN
    INSERT INTO responsibility_changes(profile_id,owner_id,summary)
      SELECT p.id,u.id,OLD.name || ' · Schedule removed' FROM profiles p JOIN users u ON u.id=OLD.owner_user_id AND u.org_id=p.org_id
      WHERE p.org_id=OLD.org_id AND (p.id=OLD.profile_id OR (OLD.profile_id IS NULL AND p.is_default_routine));
  END IF;
  IF TG_OP <> 'DELETE' AND NEW.owner_user_id IS NOT NULL THEN
    INSERT INTO responsibility_changes(profile_id,owner_id,summary)
      SELECT p.id,u.id,concat_ws(' · ', NEW.name, CASE WHEN NEW.enabled THEN 'Enabled' ELSE 'Paused' END, NEW.schedule, NEW.timezone)
      FROM profiles p JOIN users u ON u.id=NEW.owner_user_id AND u.org_id=p.org_id
      WHERE p.org_id=NEW.org_id AND (p.id=NEW.profile_id OR (NEW.profile_id IS NULL AND p.is_default_routine));
  END IF;
  RETURN NULL;
END $$;
CREATE TRIGGER schedule_responsibility_log AFTER INSERT OR UPDATE OR DELETE ON agent_routines
  FOR EACH ROW EXECUTE FUNCTION record_schedule_responsibility();
