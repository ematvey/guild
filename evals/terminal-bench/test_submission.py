import unittest

from common import accepted_submission, build_container_prompt


class SubmissionTests(unittest.TestCase):
    def test_submission(self):
        member = dict(id="peer", status="idle")
        swarm = dict(task_id="task", members=[member])
        comment = dict(task_id="task", sender_member_id="peer", body="SUBMIT trial")
        def accept(c):
            return accepted_submission("task", "trial", swarm, [c])

        self.assertIs(accept(comment), comment)
        for change in [dict(sender_member_id=None), dict(sender_member_id="other"),
                       dict(task_id="other"), dict(body="SUBMIT other"),
                       dict(body="Planning to SUBMIT trial"), dict(body="done")]:
            self.assertIsNone(accept(comment | change))
        for change in [dict(status="working"), dict(pending_wakeup=True)]:
            swarm["members"] = [member, dict(id="other", status="idle") | change]
            self.assertIsNone(accept(comment))

    def test_only_swarm_receives_submission_protocol(self):
        for mode in ("single", "swarm"):
            prompt = build_container_prompt("Task", "trial", "/app", mode=mode)
            self.assertEqual("SUBMIT trial" in prompt, mode == "swarm")

    def test_configurable_submission_authority(self):
        from setup_eval_swarm import _profile_specs
        specs = {p["slug"]: p for p in _profile_specs("general", "pool")}
        for prefix in ("eval-", "eval-guild-"):
            for role in ("operator", "verifier", "lead"):
                blocked = specs[prefix + role].get("mcp_policy", {}).get("tool_denylist", [])
                self.assertEqual("guild-tools:task_comment_post" in blocked, role != "lead")
                self.assertNotIn("guild-tools:swarm_files", blocked)
