import unittest

from common import build_container_prompt


class ContainerPromptTests(unittest.TestCase):
    def test_swarm_composition_and_order_come_from_swarm_configuration(self):
        for harness in ("pi", "guild"):
            with self.subTest(harness=harness):
                prompt = build_container_prompt(
                    "Check the result.", "trial", "/app", mode="swarm", harness=harness
                )
                intro = prompt.split("## Execution Environment")[0]
                self.assertIn("Guild Swarm", intro)
                self.assertNotRegex(intro, "Operator|Verifier|task_swarm_spawn_worker|status=")
                self.assertIn("docker exec trial", prompt)
                self.assertTrue(prompt.endswith("Check the result.\n"))

    def test_single_agent_remains_independent(self):
        prompt = build_container_prompt("Check the result.", "trial", "/app", mode="single")
        self.assertIn("single autonomous agent", prompt)
        self.assertNotIn("Swarm", prompt)
