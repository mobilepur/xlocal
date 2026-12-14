package cmd

import (
	"context"
	"fmt"
	"maps"
	"os"
	"os/signal"
	"sort"
	"strings"
	"syscall"

	"github.com/charmbracelet/huh"
	"github.com/spf13/cobra"

	"github.com/MobilePur/xlocal/internal/analyze"
	"github.com/MobilePur/xlocal/internal/android"
	"github.com/MobilePur/xlocal/internal/keychain"
	"github.com/MobilePur/xlocal/internal/llm"
	"github.com/MobilePur/xlocal/internal/settings"
	"github.com/MobilePur/xlocal/internal/translate"
	"github.com/MobilePur/xlocal/internal/ui"
	"github.com/MobilePur/xlocal/internal/xcstrings"
)

// Version is set at build time via -ldflags by GoReleaser.
var Version = "dev"

var (
	flagKey    string
	flagDryRun bool
)

var rootCmd = &cobra.Command{
	Use:   "xlocal",
	Short: "Translate missing Xcode and Android strings with Claude or ChatGPT",
	Long: `xlocal scans .xcstrings String Catalogs and configured Android resource roots, shows which
translations are missing, and fills the gaps using the Anthropic API or your
Claude or ChatGPT subscription.

Run it from anywhere inside your project (it finds the xlocal-config.json
upwards), or from a parent folder (it discovers projects and asks).`,
	Version:       Version,
	SilenceUsage:  true,
	SilenceErrors: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		return runTranslateFlow()
	},
}

func Execute() {
	if err := rootCmd.Execute(); err != nil {
		if err == huh.ErrUserAborted {
			fmt.Println(ui.Dim.Render("Cancelled."))
			os.Exit(0)
		}
		fmt.Fprintln(os.Stderr, ui.Error.Render("✗ ")+err.Error())
		os.Exit(1)
	}
}

func init() {
	rootCmd.PersistentFlags().StringVar(&flagKey, "key", "", "name of the stored API key to use for this run")
	rootCmd.Flags().BoolVar(&flagDryRun, "dry-run", false, "show what would be translated without calling the API")
}

func runTranslateFlow() error {
	pc, err := resolveProject()
	if err != nil {
		return err
	}
	fmt.Println(ui.Dim.Render("Project: " + pc.Root))

	reports, err := analyzeProject(pc)
	if err != nil {
		return err
	}
	plan, err := planReferenceCopies(pc)
	if err != nil {
		return err
	}
	// Copies from reference catalogs need no model; only the rest is shown as
	// missing and offered for translation.
	reports = plan.withoutCopied(reports)
	printStatus(reports, pc.Root)
	printReferencePlan(plan, pc.Root, flagDryRun)

	totalMissing := 0
	for _, r := range reports {
		totalMissing += len(r.Missing)
	}

	if flagDryRun {
		if totalMissing > 0 {
			printDryRun(reports, pc)
		}
		return nil
	}

	if len(plan.Copies) > 0 {
		fmt.Println()
		if err := applyReferenceCopies(plan.Copies, pc.Root); err != nil {
			return err
		}
	}

	if totalMissing == 0 {
		fmt.Println("\n" + ui.Success.Render("✓ All supported translations are complete!"))
		return nil
	}

	// Select the catalog(s) to translate.
	selected, err := selectMissing(reports, pc.Root)
	if err != nil {
		return err
	}
	if len(selected) == 0 {
		return nil
	}

	// Narrow down to a batch.
	batch, err := selectBatch(selected, func(path string) []string {
		return pc.configFor(path).BaseLanguages
	})
	if err != nil {
		return err
	}
	if len(batch) == 0 {
		return nil
	}

	// API key and model are only needed once we actually translate.
	store := keychain.New()
	globalSettings, err := settings.Load()
	if err != nil {
		return err
	}
	if needsProviderSetup(globalSettings, store, flagKey, batch, pc) {
		if err := setupProviderForFirstRun(globalSettings); err != nil {
			return err
		}
	}
	getKey := func() (string, error) { return resolveAPIKey(store, globalSettings, flagKey) }
	clients, modelIDs, err := resolveClients(context.Background(), getKey, batch, pc, globalSettings)
	if err != nil {
		return err
	}

	fmt.Printf("\n%s %d translations in %d keys · model %s\n",
		ui.Title.Render("Translating"), len(batch), len(uniqueKeys(batch)), ui.Accent.Render(strings.Join(modelIDs, ", ")))
	fmt.Println(ui.Dim.Render("Press Ctrl+C to stop — finished translations can still be saved."))

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	clientFor := func(path string) llm.Completer {
		return clients[path]
	}
	// Options are resolved per catalog: untranslatable words, formality and a
	// custom prompt can each differ between nested configs.
	optsFor := func(path string) translate.Options {
		cfg := pc.configFor(path)
		return translate.Options{
			Template:            cfg.CustomPrompt,
			UntranslatableWords: cfg.UntranslatableWords,
			FormalLanguages:     cfg.FormalLanguages,
			ChunkSize:           cfg.ChunkSize,
		}
	}

	results := runTranslations(ctx, clientFor, batch, optsFor)
	stop()

	// Offer a retry round for failures (skipping cancelled items).
	results = retryFailures(results, clientFor, optsFor)

	ok, failed := splitResults(results)
	printRunSummary(ok, failed)
	if len(ok) == 0 {
		return fmt.Errorf("no translations to save")
	}

	// Review warnings for brand words that got translated anyway.
	printViolationWarnings(ok, pc)

	var save bool
	err = huh.NewForm(huh.NewGroup(
		huh.NewConfirm().
			Title(fmt.Sprintf("Save %d translations for %d source file(s)?", len(ok), len(filesOf(ok)))).
			Value(&save),
	)).Run()
	if err != nil {
		return err
	}
	if !save {
		fmt.Println(ui.Dim.Render("Nothing saved."))
		return nil
	}

	return writeResults(ok, pc.Root)
}

// cliConcurrency is how many CLI processes run at once; each one is heavy.
const (
	apiConcurrency = 4
	cliConcurrency = 2
)

// batches reports whether an item is translated together with others: the
// backend has expensive calls, chunking is not switched off, and there is no
// custom prompt (it is written for a single string).
func batches(client llm.Completer, opts translate.Options) bool {
	_, ok := client.(llm.Batcher)
	return ok && opts.ChunkSize != 1 && opts.Template == ""
}

// runTranslations translates the batch with live output. API items run one
// call per string; CLI items are grouped into chunks. optsFor yields the
// translation options for a catalog path, so each item is prompted with the
// config effective at its own catalog.
func runTranslations(ctx context.Context, clientFor func(path string) llm.Completer, batch []analyze.Missing, optsFor func(path string) translate.Options) []translate.Result {
	done := 0
	total := len(batch)
	counterWidth := len(fmt.Sprint(total))

	langs := make([]string, len(batch))
	for i, m := range batch {
		langs[i] = m.TargetLanguage
	}
	langWidth := ui.MaxLangWidth(langs)

	report := func(r translate.Result) {
		done++
		prefix := ui.Dim.Render(fmt.Sprintf("[%*d/%d]", counterWidth, done, total))
		lang := ui.LangPadded(r.Missing.TargetLanguage, langWidth)
		if r.Err != nil {
			if ctx.Err() != nil {
				return // don't spam lines for cancelled leftovers
			}
			fmt.Printf("%s %s %s  %s\n", prefix, lang, r.Missing.Key, ui.Error.Render("✗ "+r.Err.Error()))
			return
		}
		fmt.Printf("%s %s %s %s\n", prefix, lang, ui.Dim.Render(r.Missing.Key+" →"), r.Translation)
	}

	single := func(ctx context.Context, m analyze.Missing) (string, error) {
		if !m.IsPlural && !translate.HasTranslatableText(m.SourceText) {
			return m.SourceText, nil
		}
		raw, err := clientFor(m.FilePath).Complete(ctx, translate.BuildPrompt(m, optsFor(m.FilePath)))
		if err != nil {
			return "", err
		}
		cleaned := translate.CleanTranslation(raw)
		if cleaned == "" {
			return "", fmt.Errorf("model returned an empty translation")
		}
		if err := translate.ValidateTranslation(cleaned, m); err != nil {
			return "", err
		}
		return cleaned, nil
	}

	// Split into single items and items to chunk. Placeholder-only strings
	// are copied without a call, so they never take a place in a chunk.
	var singles, chunked []int
	for i, m := range batch {
		if batches(clientFor(m.FilePath), optsFor(m.FilePath)) && (m.IsPlural || translate.HasTranslatableText(m.SourceText)) {
			chunked = append(chunked, i)
		} else {
			singles = append(singles, i)
		}
	}

	results := make([]translate.Result, len(batch))

	if len(singles) > 0 {
		items := make([]analyze.Missing, len(singles))
		concurrency := apiConcurrency
		for n, i := range singles {
			items[n] = batch[i]
			if _, ok := clientFor(batch[i].FilePath).(llm.Batcher); ok {
				concurrency = cliConcurrency
			}
		}
		for n, r := range translate.Run(ctx, items, concurrency, single, report) {
			results[singles[n]] = r
		}
	}

	// Strings can share a call if backend, language, platform and prompt
	// options are the same. The chunk size is part of the options.
	group := func(i int) string {
		m := batch[i]
		return fmt.Sprintf("%p|%s|%s|%s|%+v", clientFor(m.FilePath), m.TargetLanguage, m.Platform, m.SourceLanguage, optsFor(m.FilePath))
	}
	var chunks [][]int
	bySize := map[int][]int{}
	var sizes []int
	for _, i := range chunked {
		size := optsFor(batch[i].FilePath).ChunkSize
		if _, ok := bySize[size]; !ok {
			sizes = append(sizes, size)
		}
		bySize[size] = append(bySize[size], i)
	}
	for _, size := range sizes {
		chunks = append(chunks, translate.Chunks(bySize[size], size, group)...)
	}
	if len(chunks) == 0 {
		return results
	}

	fmt.Println(ui.Dim.Render(fmt.Sprintf("%d strings in %d CLI call(s), %d at a time. Results appear as each chunk finishes.", len(chunked), len(chunks), cliConcurrency)))
	finished := 0
	translate.RunChunks(len(chunks), cliConcurrency, func(c int) []translate.Result {
		items := make([]analyze.Missing, len(chunks[c]))
		for n, i := range chunks[c] {
			items[n] = batch[i]
		}
		path := items[0].FilePath
		return translate.TranslateChunk(ctx, clientFor(path), items, optsFor(path), single)
	}, func(c int, chunk []translate.Result) {
		finished++
		if ctx.Err() == nil {
			fmt.Println(ui.Title.Render(fmt.Sprintf("Chunk %d/%d · %s · %d strings", finished, len(chunks), chunk[0].Missing.TargetLanguage, len(chunk))))
		}
		for n, r := range chunk {
			results[chunks[c][n]] = r
			report(r)
		}
	})
	return results
}

// retryFailures offers one interactive retry round for failed translations.
func retryFailures(results []translate.Result, clientFor func(path string) llm.Completer, optsFor func(path string) translate.Options) []translate.Result {
	var failedIdx []int
	for i, r := range results {
		if r.Err != nil && r.Err != context.Canceled {
			failedIdx = append(failedIdx, i)
		}
	}
	if len(failedIdx) == 0 {
		return results
	}

	var retry bool
	err := huh.NewForm(huh.NewGroup(
		huh.NewConfirm().
			Title(fmt.Sprintf("%d translations failed. Retry them?", len(failedIdx))).
			Value(&retry),
	)).Run()
	if err != nil || !retry {
		return results
	}

	var toRetry []analyze.Missing
	for _, i := range failedIdx {
		toRetry = append(toRetry, results[i].Missing)
	}

	retried := runTranslations(context.Background(), clientFor, toRetry, optsFor)
	for n, i := range failedIdx {
		results[i] = retried[n]
	}
	return results
}

func splitResults(results []translate.Result) (ok, failed []translate.Result) {
	for _, r := range results {
		if r.Err == nil {
			ok = append(ok, r)
		} else {
			failed = append(failed, r)
		}
	}
	return ok, failed
}

func printRunSummary(ok, failed []translate.Result) {
	fmt.Println()
	if len(failed) > 0 {
		fmt.Println(ui.Warn.Render(fmt.Sprintf("⚠ %d done, %d failed or skipped", len(ok), len(failed))))
	} else {
		fmt.Println(ui.Success.Render(fmt.Sprintf("✓ All %d translations done", len(ok))))
	}
}

func printViolationWarnings(ok []translate.Result, pc *projectContext) {
	violations := map[string][]string{} // word -> keys
	for _, r := range ok {
		untranslatable := pc.configFor(r.Missing.FilePath).UntranslatableWords
		if len(untranslatable) == 0 {
			continue
		}
		for _, word := range analyze.CheckUntranslatableWords(r.Missing.SourceText, r.Translation, untranslatable) {
			violations[word] = append(violations[word], r.Missing.Key)
		}
	}
	for word, keys := range violations {
		fmt.Println(ui.Warn.Render(fmt.Sprintf("⚠ %q may have been translated in: %s", word, strings.Join(dedupe(keys), ", "))))
	}
}

func dedupe(items []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range items {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

func filesOf(results []translate.Result) map[string][]translate.Result {
	byFile := map[string][]translate.Result{}
	for _, r := range results {
		byFile[r.Missing.FilePath] = append(byFile[r.Missing.FilePath], r)
	}
	return byFile
}

// writeResults applies the successful translations to their catalogs, one
// load/save per file.
func writeResults(ok []translate.Result, root string) error {
	for _, r := range ok {
		if err := translate.ValidateTranslation(r.Translation, r.Missing); err != nil {
			return err
		}
	}
	byFile := filesOf(ok)
	// Re-read Android sources before any writes: the prompt must still refer to
	// the current source text and format, even if a file changed during the API call.
	for path, results := range byFile {
		if results[0].Missing.Platform != analyze.PlatformAndroid {
			continue
		}
		catalog, err := android.Load(path, results[0].Missing.SourceLanguage)
		if err != nil {
			return err
		}
		entries := map[string]android.Entry{}
		for _, entry := range catalog.Entries {
			entries[android.ResourceID(entry.Key, entry.PluralForms != nil)] = entry
		}
		for _, r := range results {
			source, exists := entries[android.ResourceID(r.Missing.Key, r.Missing.IsPlural)]
			text := source.Text
			if r.Missing.IsPlural {
				text = source.PluralForms["other"]
			}
			if !exists || !source.Translatable || source.SkipReason != "" || text != r.Missing.SourceText || source.Formatted == r.Missing.AndroidUnformatted || !maps.Equal(source.PluralForms, r.Missing.SourcePluralForms) {
				return fmt.Errorf("Android source changed during translation: %s %s — run xlocal again", path, r.Missing.Key)
			}
		}
	}

	paths := make([]string, 0, len(byFile))
	for path := range byFile {
		paths = append(paths, path)
	}
	sort.Strings(paths)

	for _, path := range paths {
		if byFile[path][0].Missing.Platform == analyze.PlatformAndroid {
			byLanguage := map[string][]android.Translation{}
			for _, r := range byFile[path] {
				change := android.Translation{Key: r.Missing.Key, Text: r.Translation}
				if r.Missing.IsPlural {
					categories, err := translate.PluralCategoriesFor(r.Missing)
					if err != nil {
						return err
					}
					change.PluralForms = translate.ParsePluralForms(r.Translation, categories)
				}
				byLanguage[r.Missing.TargetLanguage] = append(byLanguage[r.Missing.TargetLanguage], change)
			}
			languages := make([]string, 0, len(byLanguage))
			for lang := range byLanguage {
				languages = append(languages, lang)
			}
			sort.Strings(languages)
			for _, lang := range languages {
				if err := android.SaveTranslations(path, lang, byLanguage[lang]); err != nil {
					return err
				}
				fmt.Printf("%s Android %s · %s (%d translations)\n", ui.Success.Render("✓ saved"), lang, displayPath(root, path), len(byLanguage[lang]))
			}
			continue
		}
		catalog, err := xcstrings.Load(path)
		if err != nil {
			return err
		}

		for _, r := range byFile[path] {
			if r.Missing.IsPlural {
				forms := translate.ParsePluralForms(r.Translation, xcstrings.PluralCategories(r.Missing.TargetLanguage))
				err = catalog.SetPluralTranslations(r.Missing.Key, r.Missing.TargetLanguage, forms)
			} else {
				err = catalog.SetTranslation(r.Missing.Key, r.Missing.TargetLanguage, r.Translation)
			}
			if err != nil {
				return err
			}
		}

		if err := catalog.Save(path); err != nil {
			return err
		}
		fmt.Printf("%s %s (%d translations)\n", ui.Success.Render("✓ saved"), displayPath(root, path), len(byFile[path]))
	}
	return nil
}

// selectMissing lets the user pick one catalog or all of them.
func selectMissing(reports []*analyze.Report, root string) ([]analyze.Missing, error) {
	var withMissing []*analyze.Report
	for _, r := range reports {
		if len(r.Missing) > 0 {
			withMissing = append(withMissing, r)
		}
	}

	if len(withMissing) == 1 {
		return withMissing[0].Missing, nil
	}

	const allFiles = -1
	options := []huh.Option[int]{}
	for i, r := range withMissing {
		label := fmt.Sprintf("%s  %s", displayPath(root, r.FilePath),
			ui.Error.Render(fmt.Sprintf("%d missing", len(r.Missing))))
		options = append(options, huh.NewOption(label, i))
	}
	total := 0
	for _, r := range withMissing {
		total += len(r.Missing)
	}
	options = append(options, huh.NewOption(fmt.Sprintf("All files  %s", ui.Error.Render(fmt.Sprintf("%d missing", total))), allFiles))

	var picked int
	err := huh.NewForm(huh.NewGroup(
		huh.NewSelect[int]().
			Title("Which catalog do you want to translate?").
			Options(options...).
			Value(&picked),
	)).Run()
	if err != nil {
		return nil, err
	}

	if picked == allFiles {
		var all []analyze.Missing
		for _, r := range withMissing {
			all = append(all, r.Missing...)
		}
		return all, nil
	}
	return withMissing[picked].Missing, nil
}

// selectBatch narrows the selection to a manageable batch of keys.
func selectBatch(selected []analyze.Missing, baseLanguagesFor func(path string) []string) ([]analyze.Missing, error) {
	keys := uniqueKeys(selected)
	var baseLanguages []string
	seenBaseLanguages := map[string]bool{}
	for _, m := range selected {
		for _, lang := range baseLanguagesFor(m.FilePath) {
			if !seenBaseLanguages[lang] {
				seenBaseLanguages[lang] = true
				baseLanguages = append(baseLanguages, lang)
			}
		}
	}

	type batchChoice struct {
		limit    int // 0 = all
		baseOnly bool
	}

	options := []huh.Option[batchChoice]{
		huh.NewOption(fmt.Sprintf("All keys (%d)", len(keys)), batchChoice{}),
	}
	for _, n := range []int{3, 10, 20} {
		if len(keys) > n {
			options = append(options, huh.NewOption(fmt.Sprintf("First %d keys", n), batchChoice{limit: n}))
		}
	}
	if len(baseLanguages) > 0 {
		options = append(options, huh.NewOption(
			fmt.Sprintf("Base languages only (%s)", strings.Join(baseLanguages, ", ")),
			batchChoice{baseOnly: true}))
	}

	if len(options) == 1 {
		return selected, nil
	}

	var choice batchChoice
	err := huh.NewForm(huh.NewGroup(
		huh.NewSelect[batchChoice]().
			Title("How much do you want to translate in this run?").
			Options(options...).
			Value(&choice),
	)).Run()
	if err != nil {
		return nil, err
	}

	if choice.baseOnly {
		var filtered []analyze.Missing
		for _, m := range selected {
			for _, lang := range baseLanguagesFor(m.FilePath) {
				if m.TargetLanguage == lang {
					filtered = append(filtered, m)
					break
				}
			}
		}
		return filtered, nil
	}

	if choice.limit > 0 && choice.limit < len(keys) {
		allowed := map[string]bool{}
		for _, key := range keys[:choice.limit] {
			allowed[key] = true
		}
		var filtered []analyze.Missing
		for _, m := range selected {
			if allowed[m.Key] {
				filtered = append(filtered, m)
			}
		}
		return filtered, nil
	}

	return selected, nil
}

func printDryRun(reports []*analyze.Report, pc *projectContext) {
	fmt.Println("\n" + ui.Title.Render("Dry run — these translations would be requested:"))
	for _, r := range reports {
		if len(r.Missing) == 0 {
			continue
		}
		fmt.Printf("\n%s\n", ui.Title.Render(displayPath(pc.Root, r.FilePath)))
		langWidth := ui.MaxLangWidth(r.TargetLanguages)
		for _, m := range r.Missing {
			fmt.Printf("  %s %s %s\n", ui.LangPadded(m.TargetLanguage, langWidth), m.Key, ui.Dim.Render("← "+m.SourceText))
		}
	}
}
