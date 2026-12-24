package skill

import "testing"

func TestSkillSectionExtraction(t *testing.T) {
	md := "# Title\r\n\r\n" +
		"Intro text.\r\n\r\n" +
		"## Planning\r\n" +
		"- Split work by module\r\n" +
		"### Sub-planning\r\n" +
		"- Keep nodes small\r\n\r\n" +
		"## Examples\r\n" +
		"```markdown\r\n" +
		"## Verification\r\n" +
		"fake heading inside fence\r\n" +
		"```\r\n\r\n" +
		"## verification ##\r\n" +
		"- Run `go test -race ./...`\r\n" +
		"### Extra Checks\r\n" +
		"- Verify no untracked files remain\r\n\r\n" +
		"## Notes\r\n" +
		"Trailing notes.\r\n"

	sk := &Skill{Name: "go-dev", Content: md}

	gotPlan := sk.PlanningNotes()
	wantPlan := "- Split work by module\n### Sub-planning\n- Keep nodes small"
	if gotPlan != wantPlan {
		t.Fatalf("PlanningNotes() =\n%q\nwant:\n%q", gotPlan, wantPlan)
	}

	gotVer := sk.VerificationChecks()
	wantVer := "- Run `go test -race ./...`\n### Extra Checks\n- Verify no untracked files remain"
	if gotVer != wantVer {
		t.Fatalf("VerificationChecks() =\n%q\nwant:\n%q", gotVer, wantVer)
	}

	if got := sk.Section("Missing"); got != "" {
		t.Fatalf("missing section should return empty, got %q", got)
	}
	var nilSkill *Skill
	if got := nilSkill.VerificationChecks(); got != "" {
		t.Fatalf("nil skill should return empty, got %q", got)
	}
}
