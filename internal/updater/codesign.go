package updater

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
)

// ParseTeamIdentifier extracts the TeamIdentifier value from `codesign -dvv`
// output. Returns "" when absent or "not set" (ad-hoc / unsigned).
func ParseTeamIdentifier(codesignOutput string) string {
	for _, line := range strings.Split(codesignOutput, "\n") {
		line = strings.TrimSpace(line)
		val, ok := strings.CutPrefix(line, "TeamIdentifier=")
		if !ok {
			continue
		}
		val = strings.TrimSpace(val)
		if val == "" || strings.EqualFold(val, "not set") {
			return ""
		}
		return val
	}
	return ""
}

// VerifyMacOSAppSignature verifies that candidateApp passes
// `codesign --verify --deep --strict` and, when currentApp is signed with a
// Developer ID TeamIdentifier, that candidateApp carries the exact same
// TeamIdentifier so an update can never downgrade a signed bundle.
func VerifyMacOSAppSignature(ctx context.Context, candidateApp, currentApp string) error {
	verifyCmd := exec.CommandContext(ctx, "codesign", "--verify", "--deep", "--strict", candidateApp)
	if out, err := verifyCmd.CombinedOutput(); err != nil {
		return fmt.Errorf("codesign verify failed for %s: %w (%s)", candidateApp, err, strings.TrimSpace(string(out)))
	}

	if strings.TrimSpace(currentApp) == "" {
		return nil
	}
	curOut, err := exec.CommandContext(ctx, "codesign", "-dvv", currentApp).CombinedOutput()
	if err != nil {
		// Current app may be unsigned during local dev; verification above already succeeded.
		return nil //nolint:nilerr // unsigned current bundle permits any verified update
	}
	curTeam := ParseTeamIdentifier(string(curOut))
	if curTeam == "" {
		return nil
	}

	candOut, err := exec.CommandContext(ctx, "codesign", "-dvv", candidateApp).CombinedOutput()
	if err != nil {
		return fmt.Errorf("read candidate codesign metadata: %w (%s)", err, strings.TrimSpace(string(candOut)))
	}
	candTeam := ParseTeamIdentifier(string(candOut))
	if candTeam != curTeam {
		return fmt.Errorf("codesign TeamIdentifier mismatch: candidate=%q want=%q", candTeam, curTeam)
	}
	return nil
}
