import unittest

from common import accepted_submission, build_container_prompt


class SubmissionTests(unittest.TestCase):
    def test_submission(self):
        task = dict(id="task", source_message_id="root", coordinator_profile_id="controller", status="needs_review")
        swarm = dict(task_id="task", workspace={"id": "team"})
        idle = dict(id="cycle", event="swarm.idle", instance_id="team", task_id="task",
                    task_status="needs_review", controller_status="completed")
        event = dict(task_id="task", author_profile_id="controller", kind="event",
                     metadata=dict(swarm_event_id="cycle", status="needs_review"))

        def accept(t=task, i=idle, c=event):
            return accepted_submission("task", "root", "controller", t, swarm, i, [c])

        self.assertIs(accept(), event)
        for change in [dict(source_message_id="other"), dict(status="done"), dict(coordinator_profile_id="peer")]:
            self.assertIsNone(accept(t=task | change))
        for change in [dict(id="old"), dict(controller_status="running"), dict(instance_id="other"), dict(task_id="other")]:
            self.assertIsNone(accept(i=idle | change))
        for change in [dict(author_profile_id="peer"), dict(kind="comment"), dict(metadata={})]:
            self.assertIsNone(accept(c=event | change))

    def test_peers_do_not_submit(self):
        self.assertNotIn("SUBMIT", build_container_prompt("Task", "trial", "/app", mode="swarm"))

    def test_configurable_submission_authority(self):
        from setup_eval_swarm import _profile_specs
        specs = {p["slug"]: p for p in _profile_specs("general", "pool")}
        for prefix in ("eval-", "eval-guild-"):
            for role in ("operator", "verifier", "lead"):
                blocked = specs[prefix + role].get("mcp_policy", {}).get("tool_denylist", [])
                self.assertIn("guild-tools:task_comment_post", blocked)
                self.assertIn("guild-tools:channel_task_update", blocked)
                self.assertNotIn("guild-tools:swarm_files", blocked)
