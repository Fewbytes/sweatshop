package report

import (
	"strings"
	"testing"
)

func TestParseStageTimingsAcceptsNamedStagesAndRejectsHostileFiles(t *testing.T) {
	got, err := ParseStageTimings([]byte(`[{"name":"lint","seconds":1.5}]`))
	if err != nil || len(got) != 1 || got[0] != (Stage{Name: "lint", DurationMS: 1500}) {
		t.Fatalf("stages = %+v, %v", got, err)
	}
	many := "[" + strings.Repeat(`{"name":"s","seconds":1},`, maxStages) + `{"name":"s","seconds":1}]`
	for name, data := range map[string]string{
		"not json":       `lint 12`,
		"no name":        `[{"seconds":1}]`,
		"negative":       `[{"name":"x","seconds":-1}]`,
		"too many":       many,
		"too large":      strings.Repeat(" ", MaxStageTimingsBytes+1),
		"wrong top type": `{"name":"x","seconds":1}`,
	} {
		if got, err := ParseStageTimings([]byte(data)); err == nil {
			t.Errorf("%s: accepted as %+v", name, got)
		}
	}
}
