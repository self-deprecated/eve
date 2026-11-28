package client

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/self-deprecated/eve/internal/config"
)

// MachineIDPath is the random id that tells this client machine's workspaces from another's.
func MachineIDPath() string { return filepath.Join(config.ClientDir(), "machine-id") }

// Workspace identifies the checkout at root on this machine: the same directory gives the same
// id on every submit, and two machines never share one. $EVE_WORKSPACE replaces it, for a
// checkout that moves or several that should count as one. The label is the directory's name.
func Workspace(root string) (id, label string, err error) {
	if real, err := filepath.EvalSymlinks(root); err == nil {
		root = real
	}
	label = filepath.Base(root)
	if env := strings.TrimSpace(os.Getenv("EVE_WORKSPACE")); env != "" {
		return env, label, nil
	}
	machine, err := machineID()
	if err != nil {
		return "", "", err
	}
	sum := sha256.Sum256([]byte(machine + "\x00" + root))
	return hex.EncodeToString(sum[:8]), label, nil
}

// machineID reads the machine id, creating it on first use.
func machineID() (string, error) {
	p := MachineIDPath()
	if b, err := os.ReadFile(p); err == nil {
		if id := strings.TrimSpace(string(b)); id != "" {
			return id, nil
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	id := hex.EncodeToString(b[:])
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return "", err
	}
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, os.ErrExist) {
		return machineID() // another eve created it first
	}
	if err != nil {
		return "", err
	}
	_, werr := f.WriteString(id + "\n")
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	return id, werr
}
