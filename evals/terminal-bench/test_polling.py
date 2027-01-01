import io
import unittest
from unittest.mock import call, patch
from urllib.error import HTTPError, URLError

from common import GuildAPIError, GuildClient


@patch("time.sleep")
@patch("urllib.request.urlopen")
class PollingTests(unittest.TestCase):
    def setUp(self):
        self.client = GuildClient("https://guild.example.com", "test", retry_poll_reads=True)

    def test_channel_mentions_use_member_directory(self, open_url, sleep):
        open_url.return_value = io.BytesIO(b'{"profiles":[{"slug":"coordinator"}]}')
        self.assertEqual(self.client.list_work_profiles(), [{"slug": "coordinator"}])
        self.assertEqual(open_url.call_args.args[0].full_url, "https://guild.example.com/api/v1/profiles")

    def test_recovers_after_repeated_timeouts(self, open_url, sleep):
        class SlowBody(io.BytesIO):
            def read(self):
                raise TimeoutError("read timed out")

        open_url.side_effect = [
            SlowBody(), TimeoutError(), URLError(TimeoutError()), ConnectionResetError(),
            HTTPError("url", 504, "timeout", {}, io.BytesIO()), TimeoutError(),
            io.BytesIO(b'{"status":"in_progress"}'),
        ]
        with self.assertLogs("common", level="WARNING"):
            self.assertEqual(self.client.get_task("task")["status"], "in_progress")
        self.assertEqual(sleep.call_args_list, [call(s) for s in (1, 2, 4, 8, 10, 10)])

    def test_does_not_repeat_uncertain_write(self, open_url, sleep):
        open_url.side_effect = TimeoutError()
        with self.assertRaises(TimeoutError):
            self.client.update_task("task", {"status": "done"})
        sleep.assert_not_called()

    def test_auth_error_is_not_an_empty_swarm(self, open_url, sleep):
        open_url.side_effect = HTTPError("url", 401, "unauthorized", {}, io.BytesIO())
        with self.assertRaises(GuildAPIError):
            self.client.get_task_swarm("task")
        sleep.assert_not_called()

    def test_setup_client_still_has_finite_retries(self, open_url, sleep):
        open_url.side_effect = TimeoutError()
        with self.assertLogs("common", level="WARNING"), self.assertRaises(TimeoutError):
            GuildClient("https://guild.example.com", "test").list_profiles()
        self.assertEqual(open_url.call_count, 5)
