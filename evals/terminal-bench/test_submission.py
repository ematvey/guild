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

    def test_submission_unified_peers(self):
        peer = dict(id="peer-1", profile_id="prof-lead", chat_id="chat-lead", status="idle", working=False)
        swarm = dict(task_id="task", peers=[peer])
        comment = dict(
            task_id="task",
            author_profile_id="prof-lead",
            metadata={"origin_chat_id": "chat-lead"},
            body="SUBMIT trial",
        )
        self.assertIs(accepted_submission("task", "trial", swarm, [comment]), comment)
        self.assertIsNone(
            accepted_submission(
                "task",
                "trial",
                dict(task_id="task", peers=[peer, dict(id="peer-2", profile_id="prof-op", status="working", working=True)]),
                [comment],
            )
        )
        self.assertIsNone(
            accepted_submission(
                "task",
                "trial",
                swarm,
                [dict(task_id="task", author_profile_id="prof-other", body="SUBMIT trial")],
            )
        )

    def test_only_swarm_receives_submission_protocol(self):
        for mode in ("single", "swarm"):
            prompt = build_container_prompt("Task", "trial", "/app", mode=mode)
            self.assertEqual("SUBMIT trial" in prompt, mode == "swarm")

    def test_configurable_submission_authority(self):
        from setup_eval_swarm import _swarm_participant_specs
        for guild_harness in (False, True):
            specs = {p["slug"]: p for p in _swarm_participant_specs("general", "pool", guild_harness=guild_harness)}
            for role in ("operator", "verifier", "lead"):
                blocked = specs[role].get("mcp_policy", {}).get("tool_denylist", [])
                self.assertEqual("guild-tools:task_comment_post" in blocked, role != "lead")
                self.assertNotIn("guild-tools:swarm_files", blocked)
