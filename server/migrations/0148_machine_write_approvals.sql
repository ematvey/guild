CREATE TABLE machine_write_approvals (
  request_event_id uuid PRIMARY KEY REFERENCES thread_events(id) ON DELETE CASCADE
);
