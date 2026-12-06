package dualcast

import (
	"testing"
)

func TestHandoffLockExcludesOtherClaim(t *testing.T) {
	dir := t.TempDir()
	release, err := TryLock(dir)
	if err != nil {
		t.Fatal(err)
	}
	if concurrent, err := TryLock(dir); err == nil {
		concurrent()
		t.Fatal("two competing protocols acquired the handoff lock")
	}
	release()
	released, err := TryLock(dir)
	if err != nil {
		t.Fatal(err)
	}
	released()
}

func TestSavedSettingsOverrideDefault(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("SPEAKER_NAME", "Original")
	if err := Write(dir, "settings.json", []byte(`{"name":"客厅音箱","air_mode":"classic"}`)); err != nil {
		t.Fatal(err)
	}
	result := ReadSettings(dir)
	if result.Name != "客厅音箱" || result.AirMode != "classic" {
		t.Fatalf("unexpected settings: %#v", result)
	}
}
