package heijunka

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

type fakeEpicCards struct {
	eligible []string
	failOn   string
	closed   []string
}

func (f *fakeEpicCards) EligibleEpics(context.Context) ([]string, error) { return f.eligible, nil }

func (f *fakeEpicCards) CloseEpic(_ context.Context, id, _ string) error {
	if id == f.failOn {
		return errors.New("bd down")
	}
	f.closed = append(f.closed, id)
	return nil
}

func TestEpicCloserClosesEligibleEpicsAndTriesTheRestAfterAFailure(t *testing.T) {
	cards := &fakeEpicCards{eligible: []string{"x-1", "x-2", "x-3"}, failOn: "x-2"}
	err := EpicCloser{Cards: cards}.Close(context.Background())
	if err == nil {
		t.Fatal("Close returned nil, want the failure on x-2")
	}
	if want := []string{"x-1", "x-3"}; !slices.Equal(cards.closed, want) {
		t.Fatalf("closed %v, want %v", cards.closed, want)
	}
}

func TestBeadsEpicsListsOnlyEpicsEligibleForClose(t *testing.T) {
	dir := t.TempDir()
	script := "#!/bin/sh\necho '[{\"epic\":{\"id\":\"x-1\"},\"eligible_for_close\":true},{\"epic\":{\"id\":\"x-2\"},\"eligible_for_close\":false}]'\n"
	if err := os.WriteFile(filepath.Join(dir, "bd"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	got, err := BeadsEpics{}.EligibleEpics(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"x-1"}; !slices.Equal(got, want) {
		t.Fatalf("eligible %v, want %v", got, want)
	}
}
