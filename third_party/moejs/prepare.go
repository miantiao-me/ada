// prepare builds a local replacement for the pinned MoeJS module.
package main

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
)

//go:embed immutable-arraybuffer.patch
var immutableArrayBufferPatch []byte

//go:embed function-location.patch
var functionLocationPatch []byte

//go:embed call-location.patch
var callLocationPatch []byte

//go:embed date-format.patch
var dateFormatPatch []byte

//go:embed uri-diagnostics.patch
var uriDiagnosticsPatch []byte

//go:embed syntax-diagnostics.patch
var syntaxDiagnosticsPatch []byte

//go:embed atomics.patch
var atomicsPatch []byte

func main() {
	if err := prepare(); err != nil {
		fmt.Fprintln(os.Stderr, "prepare MoeJS:", err)
		os.Exit(1)
	}
}

func prepare() error {
	const module = "github.com/MoeForge/moejs"
	download := exec.Command("go", "mod", "download", "-modfile=go.mod", "-json", module)
	download.Stderr = os.Stderr
	out, err := download.Output()
	if err != nil {
		return fmt.Errorf("download %s: %w", module, err)
	}
	var upstream struct{ Version, Dir string }
	if err := json.Unmarshal(out, &upstream); err != nil {
		return err
	}
	if upstream.Version == "" || upstream.Dir == "" {
		return errors.New("missing source directory for the pinned MoeJS module")
	}
	if err := os.MkdirAll("build", 0755); err != nil {
		return err
	}
	staging, err := os.MkdirTemp("build", ".moejs-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(staging)

	patches := [][]byte{immutableArrayBufferPatch, functionLocationPatch, callLocationPatch, dateFormatPatch, uriDiagnosticsPatch, syntaxDiagnosticsPatch, atomicsPatch}
	sum := sha256.Sum256(bytes.Join(patches, nil))
	patched := filepath.Join("build", fmt.Sprintf("moejs-%s-%x", upstream.Version, sum[:8]))
	if _, err := os.Stat(patched); errors.Is(err, os.ErrNotExist) {
		source := filepath.Join(staging, "source")
		if err := os.CopyFS(source, os.DirFS(upstream.Dir)); err != nil {
			return err
		}
		for _, patch := range patches {
			apply := exec.Command("git", "apply", "--directory="+filepath.ToSlash(source), "-")
			apply.Stdin, apply.Stderr = bytes.NewReader(patch), os.Stderr
			if err := apply.Run(); err != nil {
				return fmt.Errorf("apply runtime compatibility patches: %w", err)
			}
		}
		if err := os.Rename(source, patched); err != nil {
			// A concurrent build may have already installed the same revision.
			if _, statErr := os.Stat(filepath.Join(patched, "go.mod")); statErr != nil {
				return err
			}
		}
	} else if err != nil {
		return err
	}

	for _, name := range []string{"mod", "sum"} {
		data, err := os.ReadFile("go." + name)
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(staging, "ada."+name), data, 0644); err != nil {
			return err
		}
	}
	modfile := filepath.Join(staging, "ada.mod")
	edit := exec.Command("go", "mod", "edit", "-modfile="+modfile, "-replace="+module+"=./"+filepath.ToSlash(patched))
	edit.Stderr = os.Stderr
	if err := edit.Run(); err != nil {
		return err
	}
	if err := os.Rename(filepath.Join(staging, "ada.sum"), filepath.Join("build", "ada.sum")); err != nil {
		return err
	}
	return os.Rename(modfile, filepath.Join("build", "ada.mod"))
}
