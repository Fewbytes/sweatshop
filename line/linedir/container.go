package linedir

import (
	"maps"
	"path/filepath"
	"regexp"
	"slices"
)

// Labels every line-created container carries. Anything that lists or removes
// a line's containers filters on LabelLine, never on a global name prefix:
// station names, generations and card ids repeat across the lines of a host.
const (
	LabelLine = "sweatshop.line"
	LabelRole = "sweatshop.role"
)

var unsafeContainerNameChars = regexp.MustCompile(`[^A-Za-z0-9_.-]`)

// LabelFlags renders labels as `--label k=v` flags in key order.
func LabelFlags(labels map[string]string) []string {
	var flags []string
	for _, k := range slices.Sorted(maps.Keys(labels)) {
		flags = append(flags, "--label", k+"="+labels[k])
	}
	return flags
}

// Name is the line's name: the base of its directory, as the controller's
// sweatshop.line label and the Quadlet units use it.
func (l Line) Name() string { return filepath.Base(l.Dir) }

// ContainerIdentity is the name and ownership labels of one container the line
// creates.
type ContainerIdentity struct {
	Name   string            // sweatshop-<line>-<role>-<id>
	Labels map[string]string // LabelLine and LabelRole
}

// ContainerIdentity names a container of the given role (viceroy, kaizen,
// maker, gemba, check) and id (generation, run id, card id) of this line.
// Characters an engine rejects in names become "_".
func (l Line) ContainerIdentity(role, id string) ContainerIdentity {
	return ContainerIdentity{
		Name:   unsafeContainerNameChars.ReplaceAllString("sweatshop-"+l.Name()+"-"+role+"-"+id, "_"),
		Labels: map[string]string{LabelLine: l.Name(), LabelRole: role},
	}
}
