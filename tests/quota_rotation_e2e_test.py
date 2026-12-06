"""Test report recognition without starting a CPA server."""

import unittest

from quota_rotation_e2e import REPORT_PREFIX, has_empty_pool_report


class ReportTests(unittest.TestCase):
    def test_requires_a_valid_empty_pool_report(self):
        report = '{"report":{"reason":"no_eligible_account","codex_accounts":0}}'
        self.assertTrue(has_empty_pool_report(f"[info] {REPORT_PREFIX}{report}\n"))
        for log in (report, REPORT_PREFIX + report[:-1], REPORT_PREFIX + report.replace(":0", ":1")):
            with self.subTest(log=log):
                self.assertFalse(has_empty_pool_report(log))
