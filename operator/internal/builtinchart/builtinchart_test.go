package builtinchart

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"strings"
	"testing"
)

// A released version's content must not change; add a version instead. Update the
// digest only together with a new version entry.
func TestChartContentIsPinnedPerVersion(t *testing.T) {
	pinned := map[string]string{
		Overlay + "@1.0.0": "593d9b2b8d9460e8b9aec35481db2552c7ff49989ce69720c4f71fd673cc5a72",
	}
	for key, want := range pinned {
		name, version, _ := strings.Cut(key, "@")
		sum := sha256.Sum256([]byte(charts[name][version]))
		if got := hex.EncodeToString(sum[:]); got != want {
			t.Errorf("%s: Chart.yaml digest is %s; a released version must not change (bump the version and pin the new one)", key, got)
		}
	}
	for name, versions := range charts {
		for version := range versions {
			if _, ok := pinned[name+"@"+version]; !ok {
				t.Errorf("%s@%s is not pinned in this test", name, version)
			}
		}
	}
}

func TestArchiveIsReproducibleAndWellFormed(t *testing.T) {
	a, err := Archive(Overlay, "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := Archive(Overlay, "1.0.0")
	if !bytes.Equal(a, b) {
		t.Fatal("the archive must be byte-for-byte reproducible")
	}

	gz, err := gzip.NewReader(bytes.NewReader(a))
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(gz)
	h, err := tr.Next()
	if err != nil {
		t.Fatal(err)
	}
	if h.Name != "aif-overlay/Chart.yaml" {
		t.Fatalf("entry %q", h.Name)
	}
	body, _ := io.ReadAll(tr)
	if string(body) != charts[Overlay]["1.0.0"] {
		t.Fatal("Chart.yaml content differs from the pinned content")
	}
	if _, err := tr.Next(); err != io.EOF {
		t.Fatalf("the chart must hold only Chart.yaml (it renders nothing), got %v", err)
	}
}

func TestValidate(t *testing.T) {
	if err := Validate(Overlay, "1.0.0"); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ chart, version, want string }{
		{"nope", "1.0.0", "no chart"},
		{Overlay, "9.9.9", "no version"},
		{Overlay, "", "no version"},
	} {
		err := Validate(c.chart, c.version)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("Validate(%q, %q) = %v, want %q", c.chart, c.version, err, c.want)
		}
	}
	if _, err := Archive("nope", "1.0.0"); err == nil {
		t.Error("Archive must refuse an unknown chart")
	}
}

func TestIsRepoAndRevision(t *testing.T) {
	if !IsRepo("aif-builtin") || IsRepo("application-collection") || IsRepo("") {
		t.Fatal("IsRepo")
	}
	if Revision(Overlay, "1.0.0") != "aif-builtin/aif-overlay@1.0.0" {
		t.Fatal(Revision(Overlay, "1.0.0"))
	}
}

func TestCheckNoValues(t *testing.T) {
	if err := CheckNoValues(Overlay, false, false); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		values, valuesFrom bool
		want               string
	}{
		{true, false, "Helm values would"},
		{false, true, "Helm valuesFrom would"},
		{true, true, "Helm values and valuesFrom would"},
	} {
		err := CheckNoValues(Overlay, c.values, c.valuesFrom)
		if err == nil || !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), "Kustomize overlay") {
			t.Errorf("CheckNoValues(%v, %v) = %v, want %q and the overlay hint", c.values, c.valuesFrom, err, c.want)
		}
	}
}
