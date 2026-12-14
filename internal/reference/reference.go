// Package reference reads String Catalogs whose translations a project
// reuses for identical keys, so they are copied instead of retranslated.
package reference

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/MobilePur/xlocal/internal/android"
	"github.com/MobilePur/xlocal/internal/xcstrings"
)

// Set holds the loaded reference catalogs in configured order. The first
// catalog that has a key wins.
type Set struct {
	catalogs []catalog
}

type catalog struct {
	path string
	file *xcstrings.File
	// byAndroidName maps an Android resource name to the catalog key it
	// stands for. Ambiguous names map to "".
	byAndroidName map[string]string
}

// Entry is one reference string with the catalog it came from.
type Entry struct {
	Path           string
	Key            string
	SourceLanguage string
	Entry          xcstrings.StringEntry
}

// Load reads the reference catalogs.
func Load(paths []string) (*Set, error) {
	set := &Set{}
	for _, path := range paths {
		file, err := xcstrings.Load(path)
		if err != nil {
			return nil, fmt.Errorf("reference catalog: %w", err)
		}
		c := catalog{path: path, file: file, byAndroidName: map[string]string{}}
		for key := range file.Strings {
			name, ok := AndroidName(key)
			if !ok {
				continue
			}
			if _, taken := c.byAndroidName[name]; taken {
				c.byAndroidName[name] = ""
				continue
			}
			c.byAndroidName[name] = key
		}
		set.catalogs = append(set.catalogs, c)
	}
	return set, nil
}

// Paths returns the reference catalog paths in configured order.
func (s *Set) Paths() []string {
	paths := make([]string, len(s.catalogs))
	for i, c := range s.catalogs {
		paths[i] = c.path
	}
	return paths
}

// Lookup finds the reference entry for an identical catalog key.
func (s *Set) Lookup(key string) (Entry, bool) {
	for _, c := range s.catalogs {
		if entry, ok := c.file.Strings[key]; ok {
			return Entry{Path: c.path, Key: key, SourceLanguage: c.file.SourceLanguage, Entry: entry}, true
		}
	}
	return Entry{}, false
}

// LookupAndroid finds the reference entry for an Android resource name: the
// catalog key itself, or a key that is the name followed by its format
// arguments ("billedTimeSuffix %@" for billedTimeSuffix). A name that more
// than one key maps to is not matched.
func (s *Set) LookupAndroid(name string) (Entry, bool) {
	for _, c := range s.catalogs {
		if entry, ok := c.file.Strings[name]; ok {
			return Entry{Path: c.path, Key: name, SourceLanguage: c.file.SourceLanguage, Entry: entry}, true
		}
		if key, ok := c.byAndroidName[name]; ok {
			if key == "" {
				return Entry{}, false
			}
			return Entry{Path: c.path, Key: key, SourceLanguage: c.file.SourceLanguage, Entry: c.file.Strings[key]}, true
		}
	}
	return Entry{}, false
}

var androidNameRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// AndroidName returns the Android resource name for a catalog key: the key
// up to the first space, when everything after it is format arguments.
func AndroidName(key string) (string, bool) {
	name, rest, _ := strings.Cut(key, " ")
	if !androidNameRE.MatchString(name) {
		return "", false
	}
	for _, field := range strings.Fields(rest) {
		if !foundationSpecifier.MatchString(field) || foundationSpecifier.FindString(field) != field {
			return "", false
		}
	}
	return name, true
}

// Value is a reference translation for one language: a plain text or the
// plural forms by CLDR category.
type Value struct {
	Text   string
	Plural map[string]string
}

// Localization returns the reviewed value of lang: every string unit must be
// in state translated and nonempty.
func (e Entry) Localization(lang string) (Value, bool) {
	loc, ok := e.Entry.Localizations[lang]
	if !ok {
		return Value{}, false
	}
	return localizationValue(loc)
}

func localizationValue(loc xcstrings.LocalizationEntry) (Value, bool) {
	if loc.Variations != nil && loc.Variations.Plural != nil {
		if loc.StringUnit != nil {
			return Value{}, false
		}
		forms := map[string]string{}
		for category, form := range loc.Variations.Plural {
			if form.StringUnit.State != xcstrings.StateTranslated || strings.TrimSpace(form.StringUnit.Value) == "" {
				return Value{}, false
			}
			forms[category] = form.StringUnit.Value
		}
		if len(forms) == 0 {
			return Value{}, false
		}
		return Value{Plural: forms}, true
	}
	if loc.StringUnit == nil || loc.StringUnit.State != xcstrings.StateTranslated || strings.TrimSpace(loc.StringUnit.Value) == "" {
		return Value{}, false
	}
	return Value{Text: loc.StringUnit.Value}, true
}

// SourceValue returns the reference's source-language value; a key without
// one stands for itself, as in Xcode.
func (e Entry) SourceValue() Value {
	if loc, ok := e.Entry.Localizations[e.SourceLanguage]; ok {
		if loc.Variations != nil && loc.Variations.Plural != nil {
			forms := map[string]string{}
			for category, form := range loc.Variations.Plural {
				forms[category] = form.StringUnit.Value
			}
			return Value{Plural: forms}
		}
		if loc.StringUnit != nil && loc.StringUnit.Value != "" {
			return Value{Text: loc.StringUnit.Value}
		}
	}
	return Value{Text: e.Key}
}

// Languages returns the languages the reference has localizations for.
func (e Entry) Languages() []string {
	langs := make([]string, 0, len(e.Entry.Localizations))
	for lang := range e.Entry.Localizations {
		langs = append(langs, lang)
	}
	return langs
}

// AndroidLocalization finds the localization for an Android language, which
// may be spelled differently (pt-rPT, iw).
func (e Entry) AndroidLocalization(lang string) (Value, bool) {
	if v, ok := e.Localization(lang); ok {
		return v, true
	}
	for candidate := range e.Entry.Localizations {
		if normalized, err := android.NormalizeLanguage(candidate); err == nil && normalized == lang {
			return e.Localization(candidate)
		}
	}
	return Value{}, false
}

// foundationSpecifier matches Foundation format specifiers and %%.
var foundationSpecifier = regexp.MustCompile(`%%|%([0-9]+\$)?([-+ #0]*)([0-9]+)?(\.[0-9]+)?(hh|ll|[hlqLztj])?([@dDiuUxXoOfFeEgGcs])`)

// ToJava converts Foundation format specifiers to Java Formatter syntax:
// %@ → %1$s, %lld → %1$d. Every argument gets an explicit position, so
// translations stay valid when they reorder arguments. Text without
// specifiers is returned unchanged. Specifiers Java cannot express are an
// error.
func ToJava(text string) (string, error) {
	var out strings.Builder
	next := 1
	last := 0
	for _, m := range foundationSpecifier.FindAllStringSubmatchIndex(text, -1) {
		chunk := text[last:m[0]]
		if strings.Contains(chunk, "%") {
			return "", fmt.Errorf("unsupported format specifier in %q", text)
		}
		out.WriteString(chunk)
		last = m[1]
		spec := text[m[0]:m[1]]
		if spec == "%%" {
			out.WriteString("%%")
			continue
		}
		group := func(i int) string {
			if m[2*i] < 0 {
				return ""
			}
			return text[m[2*i]:m[2*i+1]]
		}
		position := next
		if p := group(1); p != "" {
			n, err := strconv.Atoi(strings.TrimSuffix(p, "$"))
			if err != nil || n < 1 {
				return "", fmt.Errorf("invalid argument position in %q", spec)
			}
			position = n
		} else {
			next++
		}
		var conversion string
		switch c := group(6); c {
		case "@", "s":
			conversion = "s"
		case "d", "D", "i", "u", "U":
			conversion = "d"
		case "F":
			conversion = "f"
		default:
			conversion = c
		}
		out.WriteString("%" + strconv.Itoa(position) + "$" + group(2) + group(3) + group(4) + conversion)
	}
	rest := text[last:]
	if strings.Contains(rest, "%") {
		return "", fmt.Errorf("unsupported format specifier in %q", text)
	}
	out.WriteString(rest)
	return out.String(), nil
}

// HasSpecifier reports whether text contains a format specifier or %%.
func HasSpecifier(text string) bool {
	return strings.Contains(text, "%")
}
