package cardsclient

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/Fewbytes/sweatshop/line/secret"
)

// Keychain looks up the secret stored under item.
type Keychain func(ctx context.Context, item string) (string, error)

// ResolveToken turns a lines.toml token reference into the token. "keychain:
// <item>" asks keychain; "file:<path>" reads a file of mode 0600 (a leading
// ~/ is the home directory). A bare value is refused, so a token pasted into
// lines.toml is noticed at once rather than silently used.
func ResolveToken(ctx context.Context, ref string, keychain Keychain) (string, error) {
	kind, value, _ := strings.Cut(ref, ":")
	switch {
	case kind == "keychain" && value != "":
		tok, err := keychain(ctx, value)
		if err != nil {
			return "", fmt.Errorf("keychain item %q: %w", value, err)
		}
		return strings.TrimSpace(tok), nil
	case kind == "file" && value != "":
		if rest, ok := strings.CutPrefix(value, "~/"); ok {
			home, err := os.UserHomeDir()
			if err != nil {
				return "", err
			}
			value = filepath.Join(home, rest)
		}
		tok, err := secret.File{Dir: filepath.Dir(value)}.Read(filepath.Base(value))
		if err != nil {
			return "", fmt.Errorf("token file %s: %w", value, err)
		}
		return tok, nil
	}
	return "", errors.New("token must be keychain:<item> or file:<path>, never the token itself")
}

// SystemKeychain reads the item with the platform's keychain tool: security
// on macOS, secret-tool (libsecret) elsewhere. The item is passed as an
// argument, never through a shell.
func SystemKeychain(ctx context.Context, item string) (string, error) {
	argv := []string{"secret-tool", "lookup", "service", item}
	if runtime.GOOS == "darwin" {
		argv = []string{"security", "find-generic-password", "-s", item, "-w"}
	}
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("%s: %w: %s", argv[0], err, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), nil
}
