package e2e_test

import (
	"os"
	"strings"
	"testing"
)

func TestPublicAPTVerificationPreservesScopedTrust(t *testing.T) {
	data, err := os.ReadFile("../ci/public-apt-smoke.sh")
	if err != nil {
		t.Fatal(err)
	}
	script := string(data)
	for _, required := range []string{
		"--network bridge", "ubuntu:24.04", "EXPECTED_FINGERPRINT",
		"Signed-By: /etc/apt/keyrings/podlaz.gpg", "apt-get update",
		"apt-cache policy podlaz", "apt-get download", "dpkg-deb -x", "podlaz version",
		"package-root/usr/lib/systemd/system/podlazd.service", "https://aidarkhusainov.github.io/podlaz/apt",
	} {
		if !strings.Contains(script, required) {
			t.Errorf("missing public verification assertion: %q", required)
		}
	}
	for _, forbidden := range []string{"apt-key", "Trusted: yes", "--privileged", "--network host", "systemctl start", `apt-get install -y --no-install-recommends "podlaz=`} {
		if strings.Contains(script, forbidden) {
			t.Errorf("unsafe public verifier operation: %q", forbidden)
		}
	}
}

func TestPublicAPTSmokeRunsAfterDeploymentAndDaily(t *testing.T) {
	production, err := os.ReadFile("../../.github/workflows/apt-repository.yml")
	if err != nil {
		t.Fatal(err)
	}
	daily, err := os.ReadFile("../../.github/workflows/public-apt-availability.yml")
	if err != nil {
		t.Fatal(err)
	}
	p, d := string(production), string(daily)
	for _, required := range []string{
		"  verify-public:", "      - deploy", "environment: apt-production",
		"PODLAZ_APT_SIGNING_FINGERPRINT", "bash scripts/ci/public-apt-smoke.sh",
	} {
		if !strings.Contains(p, required) {
			t.Errorf("production missing: %q", required)
		}
	}
	for _, required := range []string{
		"  schedule:", "  workflow_dispatch:", "environment: apt-production",
		"PODLAZ_APT_SIGNING_FINGERPRINT", "bash scripts/ci/public-apt-smoke.sh",
		"bash scripts/ci/public-apt-release.sh",
		"bash scripts/e2e/public-apt-systemd-guest.sh",
		"PODLAZ_APT_CURRENT_COMMIT: ${{ needs.resolve.outputs.commit }}",
		"PODLAZ_APT_CURRENT_SHA256: ${{ needs.resolve.outputs.digest }}",
	} {
		if !strings.Contains(d, required) {
			t.Errorf("daily verification missing: %q", required)
		}
	}
	if strings.Count(d, "PODLAZ_APT_EXPECTED_VERSION: ${{ needs.resolve.outputs.version }}") != 2 {
		t.Fatal("smoke and installed upgrade must use the same release version")
	}
	if strings.Contains(d, "continue-on-error:") || strings.Contains(d, "pull_request:") ||
		strings.Contains(d, "--published-candidate") {
		t.Fatal("public APT drift must fail independent deployment monitoring")
	}
	guest, err := os.ReadFile("public-apt-systemd-guest.sh")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(guest), `CURRENT_VERSION="${PODLAZ_APT_EXPECTED_VERSION:?`) {
		t.Fatal("guest must use the requested release instead of a historical pin")
	}
}

func TestSignedAPTRepositoryGuestChecksPublishedCandidateSeparately(t *testing.T) {
	workflow := readAPTContractFile(t, "../../.github/workflows/hosted-apt-repository.yml")
	local, public, found := strings.Cut(workflow, "\n  public-https-systemd-guest:")
	if !found || !strings.Contains(local, "bash scripts/e2e/hosted-apt-repository.sh") ||
		strings.Contains(local, "--published-candidate") {
		t.Fatal("local signed repository and deployed APT must have independent qualification jobs")
	}
	for _, required := range []string{
		"bash scripts/e2e/public-apt-systemd-guest.sh --published-candidate",
		"PODLAZ_APT_SIGNING_FINGERPRINT:", "GH_REPO:", "GH_TOKEN:",
	} {
		if !strings.Contains(public, required) {
			t.Errorf("missing public candidate verification step %q", required)
		}
	}
	for _, forbidden := range []string{"gh release download", "PODLAZ_APT_CURRENT_", "PODLAZ_APT_EXPECTED_VERSION", "continue-on-error:"} {
		if strings.Contains(public, forbidden) {
			t.Errorf("public guest must resolve and verify the deployed candidate, found %q", forbidden)
		}
	}
	guest := readAPTContractFile(t, "public-apt-systemd-guest.sh")
	update := strings.Index(guest, "guest apt-get update")
	resolve := strings.Index(guest, `REQUESTED_VERSION="${candidate}"`)
	install := strings.Index(guest, "apt-get install -y \"podlaz=")
	if update < 0 || resolve <= update || install <= resolve ||
		!strings.Contains(guest, "bash scripts/ci/public-apt-release.sh") {
		t.Fatal("the signed index must select the matching GitHub Release before guest installation")
	}
}
