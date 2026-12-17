-- Hosted sandbox tools renamed: bash->exec, read_file->read,
-- write_file->write, edit_file->edit. Stored Profile approval lists and
-- Member approval overrides carry the old keys; add the new keys so trust
-- survives the rename. Keep the old keys because paired-Machine tools keep
-- the read_file/write_file/edit_file names.
UPDATE profiles
SET mcp_policy = jsonb_set(mcp_policy, '{approval_required_tools}', (
  SELECT jsonb_agg(DISTINCT name ORDER BY name)
  FROM (
    SELECT jsonb_array_elements_text(mcp_policy->'approval_required_tools') AS name
    UNION ALL
    SELECT CASE name
      WHEN 'bash' THEN 'exec'
      WHEN 'read_file' THEN 'read'
      WHEN 'write_file' THEN 'write'
      WHEN 'edit_file' THEN 'edit'
    END
    FROM jsonb_array_elements_text(mcp_policy->'approval_required_tools') AS name
  ) AS names
  WHERE name IS NOT NULL
))
WHERE jsonb_typeof(mcp_policy->'approval_required_tools') = 'array'
  AND EXISTS (
    SELECT 1 FROM jsonb_array_elements_text(mcp_policy->'approval_required_tools') AS name
    WHERE name IN ('bash', 'read_file', 'write_file', 'edit_file')
  );

UPDATE users
SET approval = jsonb_set(approval, '{overrides}', COALESCE(approval->'overrides', '{}'::jsonb) || mapped.added)
FROM (
  SELECT u.id, COALESCE((
    SELECT jsonb_object_agg(
      CASE e.key
        WHEN 'bash' THEN 'exec'
        WHEN 'read_file' THEN 'read'
        WHEN 'write_file' THEN 'write'
        WHEN 'edit_file' THEN 'edit'
      END,
      e.value
    )
    FROM jsonb_each(u.approval->'overrides') AS e
    WHERE e.key IN ('bash', 'read_file', 'write_file', 'edit_file')
      AND NOT (u.approval->'overrides' ? (CASE e.key
        WHEN 'bash' THEN 'exec'
        WHEN 'read_file' THEN 'read'
        WHEN 'write_file' THEN 'write'
        WHEN 'edit_file' THEN 'edit'
      END))
  ), '{}'::jsonb) AS added
  FROM users AS u
  WHERE u.approval IS NOT NULL
    AND jsonb_typeof(u.approval->'overrides') = 'object'
) AS mapped
WHERE users.id = mapped.id
  AND mapped.added <> '{}'::jsonb;
