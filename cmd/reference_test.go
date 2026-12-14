package cmd

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MobilePur/xlocal/internal/android"
	"github.com/MobilePur/xlocal/internal/xcstrings"
)

// referenceProject copies testdata/referenceproject to a temp dir and
// returns the Android project root inside it.
func referenceProject(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	src := filepath.Join("..", "testdata", "referenceproject")
	err = filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, path)
		target := filepath.Join(dir, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, 0o644)
	})
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Join(dir, "android")
}

func TestReferencePlanAndroid(t *testing.T) {
	root := referenceProject(t)
	pc, err := newProjectContext(root)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := planReferenceCopies(pc)
	if err != nil {
		t.Fatal(err)
	}

	got := map[string]referenceCopy{}
	for _, c := range plan.Copies {
		got[c.Language+"/"+c.Key] = c
	}
	if len(got) != 4 {
		t.Fatalf("copies: %+v", plan.Copies)
	}
	if c := got["de/business"]; c.Text != "Unternehmen" || c.Previous != "Geschäft" {
		t.Errorf("business: %+v", c)
	}
	if c := got["de/greeting"]; c.Text != "Hallo, %1$s!" || c.Previous != "" {
		t.Errorf("greeting: %+v", c)
	}
	if c := got["de/pageOfPages"]; c.Text != "Seite %1$d von %2$d" {
		t.Errorf("pageOfPages: %+v", c)
	}
	if c := got["de/days"]; c.PluralForms["one"] != "%1$d Tag" || c.PluralForms["other"] != "%1$d Tage" || len(c.PluralForms) != 2 {
		t.Errorf("days: %+v", c)
	}
	if len(plan.Warnings) != 1 || !strings.Contains(plan.Warnings[0], "changed: source text differs") {
		t.Errorf("warnings: %v", plan.Warnings)
	}

	reports, err := analyzeProject(pc)
	if err != nil {
		t.Fatal(err)
	}
	remaining := map[string]bool{}
	for _, r := range plan.withoutCopied(reports) {
		for _, m := range r.Missing {
			remaining[m.TargetLanguage+"/"+m.Key] = true
		}
	}
	for _, want := range []string{"de/changed", "de/onlyAndroid", "fr/business", "fr/days", "fr/greeting"} {
		if !remaining[want] {
			t.Errorf("%s should still go to the model; remaining %v", want, remaining)
		}
	}
	for key := range got {
		if remaining[key] {
			t.Errorf("%s is copied and still sent to the model", key)
		}
	}

	if err := applyReferenceCopies(plan.Copies, root); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(root, "app", "src", "main", "res", "values", "strings.xml")
	catalog, err := android.Load(source, "en")
	if err != nil {
		t.Fatal(err)
	}
	de := catalog.Localizations["de"]
	if de["string/business"].Text != "Unternehmen" || de["string/greeting"].Text != "Hallo, %1$s!" || de["plurals/days"].PluralForms["other"] != "%1$d Tage" {
		t.Errorf("saved de: %+v", de)
	}

	// A second run finds nothing more to copy.
	again, err := planReferenceCopies(pc)
	if err != nil {
		t.Fatal(err)
	}
	if len(again.Copies) != 0 {
		t.Errorf("copies after apply: %+v", again.Copies)
	}
}

func TestReferencePlanXcode(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	writeTestConfig(t, root, `{"targetLanguages":["en","de"],"referenceCatalogs":["Shared/Reference.xcstrings"]}`)
	write := func(rel, content string) string {
		path := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		return path
	}
	write("Shared/Reference.xcstrings", `{"sourceLanguage":"en","version":"1.0","strings":{
		"business":{"localizations":{"en":{"stringUnit":{"state":"translated","value":"Business"}},"de":{"stringUnit":{"state":"translated","value":"Unternehmen"}}}},
		"save":{"localizations":{"de":{"stringUnit":{"state":"translated","value":"Sichern"}}}}}}`)
	target := write("App/Localizable.xcstrings", `{"sourceLanguage":"en","version":"1.0","strings":{
		"business":{"localizations":{"en":{"stringUnit":{"state":"translated","value":"Business"}}}},
		"save":{"localizations":{"de":{"stringUnit":{"state":"translated","value":"Speichern"}}}}}}`)

	pc, err := newProjectContext(root)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := planReferenceCopies(pc)
	if err != nil {
		t.Fatal(err)
	}
	// The reference catalog itself is a catalog of the project; it must not
	// copy into itself.
	if len(plan.Copies) != 2 {
		t.Fatalf("copies: %+v", plan.Copies)
	}
	if err := applyReferenceCopies(plan.Copies, root); err != nil {
		t.Fatal(err)
	}
	catalog, err := xcstrings.Load(target)
	if err != nil {
		t.Fatal(err)
	}
	if v := catalog.Strings["business"].Localizations["de"].StringUnit.Value; v != "Unternehmen" {
		t.Errorf("business de = %q", v)
	}
	if v := catalog.Strings["save"].Localizations["de"].StringUnit.Value; v != "Sichern" {
		t.Errorf("save de = %q (reference wins)", v)
	}
}
