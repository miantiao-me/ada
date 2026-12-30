package cli

import (
	"io"
	"os"
	"strings"
	"testing"

	"golang.org/x/mod/modfile"
)

func TestCLILicenses(t *testing.T) {
	data, err := os.ReadFile("../../go.mod")
	if err != nil {
		t.Fatal(err)
	}
	mod, err := modfile.Parse("go.mod", data, nil)
	if err != nil {
		t.Fatal(err)
	}

	t.Chdir(t.TempDir())
	t.Setenv("ADA_OFFLINE", "1")
	var out, stderr strings.Builder
	if code := Run(t.Context(), []string{"--licenses"}, nil, &out, &stderr); code != 0 || stderr.Len() != 0 {
		t.Fatalf("--licenses exited %d: %s", code, stderr.String())
	}
	ids, notices, _ := strings.Cut(out.String(), "\n\n")
	if ids != "MIT\nApache-2.0\nUnicode-3.0\nICU\nBSD-3-Clause\nBSD-2-Clause\nOFL-1.1\nBSD-1-Clause\nSunPro" {
		t.Errorf("unexpected license list %q", ids)
	}
	// Include platform-specific dependencies even when testing on another OS.
	for _, r := range mod.Require {
		if !strings.Contains(notices, "\n"+r.Mod.Path+" "+r.Mod.Version+"\n") {
			t.Errorf("review third_party/GO_NOTICES for %s", r.Mod)
		}
	}
	for _, text := range []string{
		"Copyright (c) 2011 Andy Balholm. All rights reserved.",
		"Redistributions in binary form must reproduce",
		"SIL OPEN FONT LICENSE Version 1.1",
		"Copyright 2011-2016 Canonical Ltd.",
		"END OF TERMS AND CONDITIONS",
		"UNICODE LICENSE V3",
		"ICU License - ICU 1.8.1 to ICU 57.1",
		"Copyright (c) 2026 egoist",
		"Copyright (c) 2020 Evan Wallace",
	} {
		if !strings.Contains(notices, text) {
			t.Errorf("missing license text %q", text)
		}
	}
}

func TestCLILicensesWriteFailure(t *testing.T) {
	r, w := io.Pipe()
	r.Close()
	defer w.Close()
	var stderr strings.Builder
	if code := Run(t.Context(), []string{"--licenses"}, nil, w, &stderr); code != 1 || !strings.Contains(stderr.String(), "WriteFailed") {
		t.Fatalf("--licenses exited %d: %s", code, stderr.String())
	}
}
