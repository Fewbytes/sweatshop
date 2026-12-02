package linedir

import (
	"reflect"
	"testing"
)

func TestContainerIdentityIsScopedToLineAndRole(t *testing.T) {
	a := Line{Dir: "/srv/lines/alpha"}.ContainerIdentity("maker", "x-1")
	b := Line{Dir: "/srv/lines/beta"}.ContainerIdentity("maker", "x-1")
	if a.Name != "sweatshop-alpha-maker-x-1" || b.Name != "sweatshop-beta-maker-x-1" {
		t.Fatalf("names = %q, %q", a.Name, b.Name)
	}
	if want := map[string]string{"sweatshop.line": "alpha", "sweatshop.role": "maker"}; !reflect.DeepEqual(a.Labels, want) {
		t.Fatalf("labels = %v, want %v", a.Labels, want)
	}
}

func TestContainerIdentityReplacesCharactersEnginesReject(t *testing.T) {
	got := Line{Dir: "/srv/lines/alpha"}.ContainerIdentity("kaizen", "run/1 a").Name
	if got != "sweatshop-alpha-kaizen-run_1_a" {
		t.Fatalf("name = %q", got)
	}
}

func TestLabelFlagsAreSortedByKey(t *testing.T) {
	got := LabelFlags(map[string]string{"sweatshop.role": "maker", "sweatshop.line": "alpha"})
	want := []string{"--label", "sweatshop.line=alpha", "--label", "sweatshop.role=maker"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("flags = %q, want %q", got, want)
	}
}
