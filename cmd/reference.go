package cmd

import (
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/MobilePur/xlocal/internal/analyze"
	"github.com/MobilePur/xlocal/internal/android"
	"github.com/MobilePur/xlocal/internal/reference"
	"github.com/MobilePur/xlocal/internal/ui"
	"github.com/MobilePur/xlocal/internal/xcstrings"
)

// referenceCopy is one translation taken from a reference catalog instead of
// a model. Previous is set when it replaces a differing translation.
type referenceCopy struct {
	FilePath       string
	Platform       analyze.Platform
	SourceLanguage string
	Key            string
	Language       string
	Text           string
	PluralForms    map[string]string
	Previous       string
	Reference      string
}

func (c referenceCopy) display() string {
	if c.PluralForms != nil {
		return pluralDisplay(c.PluralForms)
	}
	return c.Text
}

func pluralDisplay(forms map[string]string) string {
	var parts []string
	for _, q := range []string{"zero", "one", "two", "few", "many", "other"} {
		if v, ok := forms[q]; ok {
			parts = append(parts, q+": "+v)
		}
	}
	return strings.Join(parts, " | ")
}

// referencePlan holds what the reference catalogs supply for a project.
type referencePlan struct {
	Copies   []referenceCopy
	Warnings []string
}

func copyID(path, key, lang string) string { return path + "\x00" + key + "\x00" + lang }

// withoutCopied drops missing translations a reference copy supplies, so
// reports show only what still goes to a model.
func (p *referencePlan) withoutCopied(reports []*analyze.Report) []*analyze.Report {
	if len(p.Copies) == 0 {
		return reports
	}
	copied := map[string]bool{}
	for _, c := range p.Copies {
		copied[copyID(c.FilePath, c.Key, c.Language)] = true
	}
	out := make([]*analyze.Report, len(reports))
	for i, r := range reports {
		cp := *r
		cp.Missing = nil
		for _, m := range r.Missing {
			if !copied[copyID(m.FilePath, m.Key, m.TargetLanguage)] {
				cp.Missing = append(cp.Missing, m)
			}
		}
		out[i] = &cp
	}
	return out
}

// planReferenceCopies compares every catalog of the project with the
// reference catalogs its config names. It reads only; applyReferenceCopies
// writes. The reference wins over a differing translation: its point is that
// identical keys read the same everywhere.
func planReferenceCopies(pc *projectContext) (*referencePlan, error) {
	plan := &referencePlan{}
	sets := map[string]*reference.Set{}
	setFor := func(paths []string) (*reference.Set, error) {
		id := strings.Join(paths, "\x00")
		if s, ok := sets[id]; ok {
			return s, nil
		}
		s, err := reference.Load(paths)
		if err != nil {
			return nil, err
		}
		sets[id] = s
		return s, nil
	}

	catalogs, err := pc.Resolver.FindCatalogs()
	if err != nil {
		return nil, err
	}
	for _, path := range catalogs {
		cfg := pc.configFor(path)
		if len(cfg.ReferenceCatalogs) == 0 || slices.Contains(cfg.ReferenceCatalogs, filepath.Clean(path)) {
			continue
		}
		set, err := setFor(cfg.ReferenceCatalogs)
		if err != nil {
			return nil, err
		}
		catalog, err := xcstrings.Load(path)
		if err != nil {
			continue // analyzeProject reports unreadable catalogs
		}
		planXcode(plan, pc, path, catalog, set, cfg.TargetLanguages, cfg.ExcludeKeys)
	}

	sources, err := pc.Resolver.FindAndroidSources()
	if err != nil {
		return nil, err
	}
	for _, path := range sources {
		cfg := pc.configFor(path)
		if len(cfg.ReferenceCatalogs) == 0 {
			continue
		}
		set, err := setFor(cfg.ReferenceCatalogs)
		if err != nil {
			return nil, err
		}
		sourceLanguage := cfg.AndroidSourceLanguage
		if sourceLanguage == "" {
			sourceLanguage = "en"
		}
		if sourceLanguage, err = android.NormalizeLanguage(sourceLanguage); err != nil {
			return nil, err
		}
		catalog, err := android.Load(path, sourceLanguage)
		if err != nil {
			return nil, err
		}
		if err := planAndroid(plan, pc, path, sourceLanguage, catalog, set, cfg.TargetLanguages, cfg.ExcludeKeys); err != nil {
			return nil, err
		}
	}
	return plan, nil
}

func planXcode(plan *referencePlan, pc *projectContext, path string, catalog *xcstrings.File, set *reference.Set, targetLanguages, excludeKeys []string) {
	keys := make([]string, 0, len(catalog.Strings))
	for key := range catalog.Strings {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		entry := catalog.Strings[key]
		if slices.Contains(excludeKeys, key) || entry.ShouldTranslate != nil && !*entry.ShouldTranslate {
			continue
		}
		ref, ok := set.Lookup(key)
		if !ok || ref.Entry.ShouldTranslate != nil && !*ref.Entry.ShouldTranslate {
			continue
		}
		target := reference.Entry{Key: key, SourceLanguage: catalog.SourceLanguage, Entry: entry}
		if !sameValue(target.SourceValue(), ref.SourceValue()) {
			plan.Warnings = append(plan.Warnings, fmt.Sprintf("%s %s: source text differs from reference %s; not copied", displayPath(pc.Root, path), key, displayPath(pc.Root, ref.Path)))
			continue
		}
		for _, lang := range targetLanguages {
			if lang == catalog.SourceLanguage {
				continue
			}
			value, ok := ref.Localization(lang)
			if !ok {
				continue
			}
			if value.Plural != nil && !hasCategories(value.Plural, xcstrings.PluralCategories(lang)) {
				continue
			}
			current, hasCurrent := entryValue(entry.Localizations[lang])
			if hasCurrent && sameValue(current, value) {
				continue
			}
			c := referenceCopy{FilePath: path, Key: key, Language: lang, Text: value.Text, PluralForms: value.Plural, Reference: ref.Path}
			if hasCurrent {
				c.Previous = valueDisplay(current)
			}
			plan.Copies = append(plan.Copies, c)
		}
	}
}

func planAndroid(plan *referencePlan, pc *projectContext, path, sourceLanguage string, catalog *android.Catalog, set *reference.Set, targetLanguages, excludeKeys []string) error {
	warn := func(key, format string, args ...any) {
		plan.Warnings = append(plan.Warnings, fmt.Sprintf("%s %s: ", displayPath(pc.Root, path), key)+fmt.Sprintf(format, args...))
	}
	for _, entry := range catalog.Entries {
		if !entry.Translatable || entry.SkipReason != "" || slices.Contains(excludeKeys, entry.Key) {
			continue
		}
		ref, ok := set.LookupAndroid(entry.Key)
		if !ok || ref.Entry.ShouldTranslate != nil && !*ref.Entry.ShouldTranslate {
			continue
		}
		plural := entry.PluralForms != nil
		source, err := toAndroid(ref.SourceValue(), entry.Formatted)
		if err != nil || !sameValue(positional(reference.Value{Text: entry.Text, Plural: entry.PluralForms}, entry.Formatted), source) {
			warn(entry.Key, "source text differs from reference %s (%q); not copied", displayPath(pc.Root, ref.Path), ref.Key)
			continue
		}
		id := android.ResourceID(entry.Key, plural)
		for _, lang := range targetLanguages {
			lang, err := android.NormalizeLanguage(lang)
			if err != nil {
				return err
			}
			if lang == sourceLanguage {
				continue
			}
			value, ok := ref.AndroidLocalization(lang)
			if !ok || (value.Plural != nil) != plural {
				continue
			}
			converted, err := toAndroid(value, entry.Formatted)
			if err != nil {
				warn(entry.Key, "%s reference value cannot be converted (%v); left to the model", lang, err)
				continue
			}
			if plural {
				categories, err := android.PluralCategories(lang)
				if err != nil {
					return fmt.Errorf("%s %s: %w", path, entry.Key, err)
				}
				if !hasCategories(converted.Plural, categories) {
					continue
				}
				// Keep only the quantities Android uses for the language.
				forms := map[string]string{}
				for _, q := range categories {
					forms[q] = converted.Plural[q]
				}
				converted.Plural = forms
			}
			if entry.Formatted && !formatsMatch(entry, converted) {
				warn(entry.Key, "%s reference value changes the format arguments; left to the model", lang)
				continue
			}
			existing, hasExisting := catalog.Localizations[lang][id]
			if hasExisting && (existing.SkipReason != "" || !existing.Translatable || existing.Formatted != entry.Formatted) {
				continue // analyze reports these
			}
			current := reference.Value{Text: existing.Text, Plural: existing.PluralForms}
			filled := hasExisting && (plural && len(existing.PluralForms) > 0 || !plural && strings.TrimSpace(existing.Text) != "")
			if filled && sameValue(current, converted) {
				continue
			}
			c := referenceCopy{FilePath: path, Platform: analyze.PlatformAndroid, SourceLanguage: sourceLanguage, Key: entry.Key, Language: lang, Text: converted.Text, PluralForms: converted.Plural, Reference: ref.Path}
			if filled {
				c.Previous = valueDisplay(current)
			}
			plan.Copies = append(plan.Copies, c)
		}
	}
	return nil
}

// toAndroid converts a reference value to Java format syntax. A resource with
// formatted="false" takes only values without any format specifier.
func toAndroid(v reference.Value, formatted bool) (reference.Value, error) {
	convert := func(s string) (string, error) {
		if !formatted {
			if reference.HasSpecifier(s) {
				return "", fmt.Errorf("format specifier in a formatted=\"false\" resource")
			}
			return s, nil
		}
		return reference.ToJava(s)
	}
	if v.Plural != nil {
		forms := map[string]string{}
		for q, s := range v.Plural {
			converted, err := convert(s)
			if err != nil {
				return reference.Value{}, err
			}
			forms[q] = converted
		}
		return reference.Value{Plural: forms}, nil
	}
	text, err := convert(v.Text)
	return reference.Value{Text: text}, err
}

// positional writes Java arguments with explicit positions (%s → %1$s), the
// form toAndroid produces, so source texts compare equal regardless of style.
func positional(v reference.Value, formatted bool) reference.Value {
	if !formatted {
		return v
	}
	convert := func(s string) string {
		if out, err := reference.ToJava(s); err == nil {
			return out
		}
		return s
	}
	if v.Plural != nil {
		forms := map[string]string{}
		for q, s := range v.Plural {
			forms[q] = convert(s)
		}
		return reference.Value{Plural: forms}
	}
	return reference.Value{Text: convert(v.Text)}
}

// formatsMatch applies the same check as a model translation: each form must
// use the arguments of a source form.
func formatsMatch(entry android.Entry, v reference.Value) bool {
	if v.Plural == nil {
		return android.ValidateFormat(entry.Text, v.Text) == nil
	}
	for _, form := range v.Plural {
		ok := false
		for _, source := range entry.PluralForms {
			if strings.TrimSpace(source) != "" && android.ValidateFormat(source, form) == nil {
				ok = true
				break
			}
		}
		if !ok {
			return false
		}
	}
	return true
}

func hasCategories(forms map[string]string, categories []string) bool {
	for _, q := range categories {
		if strings.TrimSpace(forms[q]) == "" {
			return false
		}
	}
	return true
}

// sameValue reports whether a has b's value. Plural forms are compared on
// b's categories, since platforms use different category sets.
func sameValue(a, b reference.Value) bool {
	if (a.Plural != nil) != (b.Plural != nil) {
		return false
	}
	if a.Plural == nil {
		return a.Text == b.Text
	}
	if len(b.Plural) == 0 {
		return false
	}
	for q, v := range b.Plural {
		if a.Plural[q] != v {
			return false
		}
	}
	return true
}

func entryValue(loc xcstrings.LocalizationEntry) (reference.Value, bool) {
	if loc.Variations != nil && loc.Variations.Plural != nil {
		forms := map[string]string{}
		for q, form := range loc.Variations.Plural {
			if strings.TrimSpace(form.StringUnit.Value) != "" {
				forms[q] = form.StringUnit.Value
			}
		}
		return reference.Value{Plural: forms}, len(forms) > 0
	}
	if loc.StringUnit != nil && strings.TrimSpace(loc.StringUnit.Value) != "" {
		return reference.Value{Text: loc.StringUnit.Value}, true
	}
	return reference.Value{}, false
}

func valueDisplay(v reference.Value) string {
	if v.Plural != nil {
		return pluralDisplay(v.Plural)
	}
	return v.Text
}

// applyReferenceCopies writes the copies, one load/save per file. It needs
// no API key.
func applyReferenceCopies(copies []referenceCopy, root string) error {
	byFile := map[string][]referenceCopy{}
	var paths []string
	for _, c := range copies {
		if _, ok := byFile[c.FilePath]; !ok {
			paths = append(paths, c.FilePath)
		}
		byFile[c.FilePath] = append(byFile[c.FilePath], c)
	}
	sort.Strings(paths)
	for _, path := range paths {
		items := byFile[path]
		if items[0].Platform == analyze.PlatformAndroid {
			byLanguage := map[string][]android.Translation{}
			for _, c := range items {
				byLanguage[c.Language] = append(byLanguage[c.Language], android.Translation{Key: c.Key, Text: c.Text, PluralForms: c.PluralForms, Replace: c.Previous != ""})
			}
			for _, lang := range slices.Sorted(maps.Keys(byLanguage)) {
				if err := android.SaveTranslations(path, lang, byLanguage[lang]); err != nil {
					return err
				}
				fmt.Printf("%s Android %s · %s (%d from reference)\n", ui.Success.Render("✓ copied"), lang, displayPath(root, path), len(byLanguage[lang]))
			}
			continue
		}
		catalog, err := xcstrings.Load(path)
		if err != nil {
			return err
		}
		for _, c := range items {
			if c.PluralForms != nil {
				err = catalog.SetPluralTranslations(c.Key, c.Language, c.PluralForms)
			} else {
				err = catalog.SetTranslation(c.Key, c.Language, c.Text)
			}
			if err != nil {
				return err
			}
		}
		if err := catalog.Save(path); err != nil {
			return err
		}
		fmt.Printf("%s %s (%d from reference)\n", ui.Success.Render("✓ copied"), displayPath(root, path), len(items))
	}
	return nil
}

// printReferencePlan lists the copies apart from model translations.
// detailed prints every copy; otherwise only counts per file and language.
func printReferencePlan(plan *referencePlan, root string, detailed bool) {
	for _, w := range plan.Warnings {
		fmt.Println(ui.Warn.Render("⚠ " + w))
	}
	if len(plan.Copies) == 0 {
		return
	}
	replacing := 0
	for _, c := range plan.Copies {
		if c.Previous != "" {
			replacing++
		}
	}
	fmt.Printf("\n%s\n", ui.Title.Render(fmt.Sprintf("From reference catalogs (no model): %d translations, %d replace a differing one", len(plan.Copies), replacing)))

	var paths []string
	byFile := map[string][]referenceCopy{}
	for _, c := range plan.Copies {
		if _, ok := byFile[c.FilePath]; !ok {
			paths = append(paths, c.FilePath)
		}
		byFile[c.FilePath] = append(byFile[c.FilePath], c)
	}
	sort.Strings(paths)
	for _, path := range paths {
		items := byFile[path]
		fmt.Printf("%s %s %s\n", "📄", displayPath(root, path), ui.Dim.Render("← "+displayPath(root, items[0].Reference)))
		langs := make([]string, 0, len(items))
		for _, c := range items {
			langs = append(langs, c.Language)
		}
		langWidth := ui.MaxLangWidth(langs)
		if detailed {
			for _, c := range items {
				line := fmt.Sprintf("  %s %s %s", ui.LangPadded(c.Language, langWidth), c.Key, ui.Dim.Render("→ ")+c.display())
				if c.Previous != "" {
					line += " " + ui.Warn.Render(fmt.Sprintf("(replaces %q)", c.Previous))
				}
				fmt.Println(line)
			}
			continue
		}
		counts := map[string][2]int{}
		var order []string
		for _, c := range items {
			n, seen := counts[c.Language]
			if !seen {
				order = append(order, c.Language)
			}
			n[0]++
			if c.Previous != "" {
				n[1]++
			}
			counts[c.Language] = n
		}
		for _, lang := range order {
			n := counts[lang]
			line := fmt.Sprintf("   %s %s", ui.LangPadded(lang, langWidth), ui.Accent.Render(fmt.Sprintf("%d to copy", n[0])))
			if n[1] > 0 {
				line += " " + ui.Warn.Render(fmt.Sprintf("(%d replace)", n[1]))
			}
			fmt.Println(line)
		}
	}
}
