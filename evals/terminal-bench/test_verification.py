import unittest
from unittest.mock import AsyncMock, patch

from verification import verification_workspace
from common import build_container_prompt


class VerificationTests(unittest.IsolatedAsyncioTestCase):
    @patch("verification.docker", new_callable=AsyncMock)
    async def test_inherits_image_and_resources_and_cleans_up_after_error(self, docker):
        docker.side_effect = ['["sha256:pristine",4294967296,2000000000]', "f"*64, "", ""]
        with self.assertRaisesRegex(RuntimeError, "interrupted"):
            async with verification_workspace("a"*12) as peer:
                self.assertEqual(peer, "f"*12)
                raise RuntimeError("interrupted")
        args = docker.await_args_list[1].args
        self.assertIn("sha256:pristine", args)
        self.assertIn("4294967296", args)
        self.assertIn("2.0", args)
        self.assertNotIn("--volumes-from", args)
        self.assertEqual(args[args.index("--network") + 1], "none")
        docker.assert_awaited_with("rm", "-f", "-v", "f"*64)

    def test_primary_is_only_submission_target(self):
        prompt = build_container_prompt("task", "original", "/app", mode="swarm", verification_id="other")
        self.assertIn("container `other`", prompt)
        self.assertIn("--only-binary=:all: --python-version", prompt)
        self.assertIn("docker exec original", prompt)
        self.assertNotIn("SUBMIT other", prompt)
