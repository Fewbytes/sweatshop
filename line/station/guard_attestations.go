package station

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"

	"github.com/Fewbytes/sweatshop/line/attest"
)

// guardAttestationFile is where the attestation the guard merged commit on
// lives. It is a file, not a database row, because `line viceroy start` runs
// in its own process and must not open the line database.
func (s *Server) guardAttestationFile(commit string) string {
	return filepath.Join(s.GuardAttestationDir, commit+".json")
}

// saveGuardAttestation keeps the signed attestation the guard just accepted
// for commit, so a later viceroy start or succession can reuse it instead of
// running the line check again. A failure is logged, never returned: the
// merge has landed, and the cost is only a re-run of the check later.
func (s *Server) saveGuardAttestation(commit string, env *attest.Envelope) {
	if s.GuardAttestationDir == "" || env == nil {
		return
	}
	if err := writeGuardAttestation(s.guardAttestationFile(commit), env); err != nil {
		log.Printf("keep guard attestation of %s: %v", commit, err)
	}
}

func writeGuardAttestation(path string, env *attest.Envelope) error {
	data, err := json.Marshal(env)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// guardAttested reports whether the guard merged commit on a trusted
// attestation whose checks all passed, and says why not when it did not.
func (s *Server) guardAttested(commit string) (bool, string, error) {
	if s.GuardAttestationDir == "" {
		return false, "no attestation directory", nil
	}
	if !fullHex.MatchString(commit) {
		return false, "", fmt.Errorf("commit %q is not a full lowercase hex object id", commit)
	}
	data, err := os.ReadFile(s.guardAttestationFile(commit))
	if errors.Is(err, fs.ErrNotExist) {
		return false, "the guard kept no attestation of it", nil
	}
	if err != nil {
		return false, "", err
	}
	var env attest.Envelope
	if err := json.Unmarshal(data, &env); err != nil {
		return false, fmt.Sprintf("kept attestation unreadable: %v", err), nil
	}
	return s.Guard.VerifyPassing(env, commit)
}
