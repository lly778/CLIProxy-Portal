package backup

import (
	"bytes"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCPRArchiveAndCompatibility(t *testing.T) {
	sources, dir := fixture(t)
	sources = archiveSources(t, sources)
	if present, err := cprBundle(dir); err != nil || present {
		t.Fatal("legacy archive must remain valid", err)
	}
	for name := range cprFiles {
		data := "private-cpr-setting"
		switch name {
		case cprDump:
			data = "PGDMPtest"
		case cprRDB:
			data = "REDIStest"
		case cprData + "/identity_hmac_secret":
			data = strings.Repeat("a", 64)
		}
		file := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		sources = append(sources, Source{Path: file, Name: name, Required: true})
	}
	key := bytes.Repeat([]byte{1}, 32)
	keyFile := filepath.Join(dir, "recovery.key")
	if err := os.WriteFile(keyFile, []byte(hex.EncodeToString(key)), 0600); err != nil {
		t.Fatal(err)
	}
	file, _, err := Create(t.Context(), sources, t.TempDir(), key)
	if err != nil {
		t.Fatal(err)
	}
	encrypted, err := os.ReadFile(file)
	if err != nil || bytes.Contains(encrypted, []byte("private-cpr-setting")) {
		t.Fatal("invalid encrypted archive", err)
	}
	dest := filepath.Join(dir, "restored")
	if err = Restore(t.Context(), file, keyFile, dest); err != nil {
		t.Fatal(err)
	}
	if ok, err := cprBundle(dest); err != nil || !ok {
		t.Fatal("missing CPR bundle", err)
	}
	if err = os.Remove(filepath.Join(dest, filepath.FromSlash(cprRDB))); err != nil {
		t.Fatal(err)
	}
	if _, err = cprBundle(dest); err == nil {
		t.Fatal("accepted partial CPR bundle")
	}
}
func TestCPRRestoreTargetsSeparate(t *testing.T) {
	p := PortalRestorePolicy{Database: filepath.Join(t.TempDir(), "portal.db")}
	targets, err := restoreTargets(p, t.TempDir(), CPRRestoreMode)
	if err != nil || len(targets) != 5 {
		t.Fatalf("CPR targets %v %v", targets, err)
	}
	for _, target := range targets {
		if !strings.HasPrefix(target.Archive, cprPrefix) || strings.Contains(target.Path, "compose.") {
			t.Fatalf("unexpected target %v", target)
		}
	}
	portal, err := restoreTargets(p, t.TempDir(), DatabaseRestoreMode)
	if err != nil || len(portal) != 2 || portal[0].Path != p.Database {
		t.Fatalf("portal targets changed %v %v", portal, err)
	}
}
