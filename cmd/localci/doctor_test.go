package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nesolva/localci/internal/capacity"
	"github.com/nesolva/localci/internal/config"
)

// A reserve that leaves nothing of the machine loads while the gate is not on; doctor is where the user hears of it.
func TestDoctorSaysAReserveTooLarge(t *testing.T) {
	file := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(file, []byte("capacity:\n  reserve: 64GiB\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	eff, err := config.Load(config.Options{Path: file, Env: func(string) string { return "" },
		Machine: capacity.Machine{CPUs: 8, TotalMemory: 24 << 30}})
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	doctorCapacity(&out, eff)
	want := "\nreserve   " + file + ":2: capacity.reserve: 64 GiB is not less than the machine's memory (24 GiB)"
	if !strings.Contains(out.String(), want) {
		t.Errorf("doctor says:\n%s\nwant it to contain:%s", out.String(), want)
	}
}
