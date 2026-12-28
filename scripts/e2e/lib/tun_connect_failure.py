"""Validate the private installed-package failure evidence for one admitted request."""

import json
import subprocess
import sys
from pathlib import Path


def verify(journal, report, previous, restore):
    marker = "podlazd: connect request failed mode=tun "
    lines = [line.partition(marker)[2] for line in journal.splitlines() if marker in line]
    if len(lines) != 1:
        raise ValueError("expected one new failed connect")
    fields = dict(item.split("=", 1) for item in lines[0].split())
    if not report.get("generated_at") or report["generated_at"] == previous or report.get("historical"):
        raise ValueError("failure report is stale")
    if fields["classification"] != "verification-failed" or fields["previous_restore"] != restore:
        raise ValueError("wrong failure class or previous-generation outcome")
    if fields["rollback_status"] != "completed" or report["rollback_status"] != "completed":
        raise ValueError("rollback incomplete")
    if fields["tun_report_status"] != "saved" or fields["tun_primary_classification"] != report["primary_classification"]:
        raise ValueError("diagnostic report was not saved for this failure")
    if fields["phase"] != report["failure_phase"] or fields["phase"] not in ("tcp-verify", "resolved-link-query-verify"):
        raise ValueError("rejected transport did not fail TCP or scoped DNS verification")
    stage = {"initial": "connectivity-verify", "protected": "privacy-connectivity-verify"}[fields["connectivity_pass"]]
    lifecycle, = [probe for probe in report["probes"] if probe["id"] == "lifecycle-failure-" + stage]
    if lifecycle["status"] != "fail":
        raise ValueError("lifecycle failure absent")
    if fields["phase"] == "resolved-link-query-verify":
        if fields["dns_query_cause"] not in ("command-timeout", "command-failure", "no-ipv4"):
            raise ValueError("unclassified or unrelated scoped lookup failure")
        if fields["dns_query_cause"] != lifecycle["failure_phase"]:
            raise ValueError("journal and lifecycle probe disagree on scoped lookup failure")
        if lifecycle["duration_ms"] < 0 or str(lifecycle["duration_ms"]) != fields["dns_query_elapsed_ms"]:
            raise ValueError("scoped lookup timing mismatch")


if __name__ == "__main__":
    cursor, prior, expected = sys.argv[1:]
    log = subprocess.run(
        ["journalctl", "--no-pager", "-o", "cat", "-u", "podlazd.service", "--after-cursor", cursor],
        check=True, stdout=subprocess.PIPE, text=True,
    )
    path = Path("/run/podlaz/diagnostics/tun-last.json")
    try:
        verify(log.stdout, json.loads(path.read_text(encoding="utf-8")), prior, expected)
    except (ValueError, KeyError, TypeError):
        raise SystemExit("connect failure evidence rejected") from None
