package log

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestMonthlyFileAppendsToEachMonthsFile(t *testing.T) {
	logDir = t.TempDir()
	now := time.Date(2026, 12, 31, 23, 59, 0, 0, time.Local)
	w := &monthlyFile{now: func() time.Time { return now }}

	if _, err := w.Write([]byte("december\n")); err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Minute)
	if _, err := w.Write([]byte("january\n")); err != nil {
		t.Fatal(err)
	}
	// A file moved aside while cs runs does not swallow later lines.
	if err := os.Rename(filepath.Join(logDir, "cs-2027-01.log"), filepath.Join(logDir, "moved")); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("after the move\n")); err != nil {
		t.Fatal(err)
	}

	for file, want := range map[string]string{
		"cs-2026-12.log": "december\n",
		"moved":          "january\n",
		"cs-2027-01.log": "after the move\n",
	} {
		got, err := os.ReadFile(filepath.Join(logDir, file))
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != want {
			t.Errorf("%s = %q, want %q", file, got, want)
		}
	}
}
