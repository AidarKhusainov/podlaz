import unittest

from scripts.e2e.lib.tun_connect_failure import verify


class ConnectFailureEvidenceTests(unittest.TestCase):
    def setUp(self):
        self.line = (
            "podlazd: connect request failed mode=tun phase=resolved-link-query-verify "
            "classification=verification-failed rollback_status=completed tun_report_status=saved "
            "tun_primary_classification=timeout connectivity_pass=initial "
            "dns_query_cause=command-timeout dns_query_elapsed_ms=15001 previous_restore=completed"
        )
        self.report = {
            "generated_at": "new",
            "failure_phase": "resolved-link-query-verify",
            "rollback_status": "completed",
            "primary_classification": "timeout",
            "probes": [{
                "id": "lifecycle-failure-connectivity-verify",
                "status": "fail",
                "failure_phase": "command-timeout",
                "duration_ms": 15001,
            }],
        }

    def test_requires_new_matched_report_and_one_terminal_for_requested_leg(self):
        verify(self.line, self.report, "old", "completed")
        for line, previous, outcome in [
            ("", "old", "completed"),
            (self.line + "\n" + self.line, "old", "completed"),
            (self.line, "new", "completed"),
            (self.line, "old", "none"),
            (self.line.replace("command-timeout", "unknown"), "old", "completed"),
            (self.line.replace("15001", "12"), "old", "completed"),
            (self.line.replace("initial", "protected"), "old", "completed"),
            (self.line.replace("saved", "write-failed"), "old", "completed"),
            (self.line.replace("rollback_status=completed", "rollback_status=failed"), "old", "completed"),
        ]:
            with self.subTest(line=line, previous=previous, outcome=outcome):
                with self.assertRaises(ValueError):
                    verify(line, self.report, previous, outcome)
