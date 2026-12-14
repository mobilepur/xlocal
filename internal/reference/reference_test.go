package reference

import (
	"testing"

	"github.com/MobilePur/xlocal/internal/xcstrings"
)

func TestToJava(t *testing.T) {
	cases := map[string]string{
		"Business":                "Business",
		"+ %@ billed":             "+ %1$s billed",
		"%lld days":               "%1$d days",
		"%@ of %@":                "%1$s of %2$s",
		"Seite %1$lld von %2$lld": "Seite %1$d von %2$d",
		"%2$@ before %1$@":        "%2$s before %1$s",
		"%.2f %%":                 "%1$.2f %%",
		"%d and %ld":              "%1$d and %2$d",
	}
	for in, want := range cases {
		got, err := ToJava(in)
		if err != nil || got != want {
			t.Errorf("ToJava(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"100%", "%*d", "50%!", "%"} {
		if got, err := ToJava(in); err == nil {
			t.Errorf("ToJava(%q) = %q, want error", in, got)
		}
	}
}

func TestAndroidName(t *testing.T) {
	cases := map[string]string{
		"business":              "business",
		"billedTimeSuffix %@":   "billedTimeSuffix",
		"pageOfPages %lld %lld": "pageOfPages",
	}
	for key, want := range cases {
		if got, ok := AndroidName(key); !ok || got != want {
			t.Errorf("AndroidName(%q) = %q, %v; want %q", key, got, ok, want)
		}
	}
	for _, key := range []string{"Hello world", "Save %@ now", "%@", "a-b"} {
		if got, ok := AndroidName(key); ok {
			t.Errorf("AndroidName(%q) = %q, want no match", key, got)
		}
	}
}

func TestLookupAndroidAmbiguous(t *testing.T) {
	file := &xcstrings.File{SourceLanguage: "en", Strings: map[string]xcstrings.StringEntry{
		"count %lld": {}, "count %@": {}, "total %lld": {},
	}}
	set := &Set{}
	c := catalog{path: "Reference.xcstrings", file: file, byAndroidName: map[string]string{}}
	for key := range file.Strings {
		name, _ := AndroidName(key)
		if _, taken := c.byAndroidName[name]; taken {
			c.byAndroidName[name] = ""
		} else {
			c.byAndroidName[name] = key
		}
	}
	set.catalogs = append(set.catalogs, c)
	if _, ok := set.LookupAndroid("count"); ok {
		t.Error("ambiguous name matched")
	}
	if e, ok := set.LookupAndroid("total"); !ok || e.Key != "total %lld" {
		t.Errorf("total: %+v, %v", e, ok)
	}
}
