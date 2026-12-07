package translate

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/MobilePur/xlocal/internal/analyze"
)

// DefaultChunkSize is how many strings go into one batched model call.
const DefaultChunkSize = 40

// Completer sends one prompt to a model and returns its text response.
type Completer interface {
	Complete(ctx context.Context, prompt string) (string, error)
}

type batchEntry struct {
	ID          string            `json:"id"`
	Key         string            `json:"key"`
	Text        string            `json:"text"`
	Comment     string            `json:"comment,omitempty"`
	Existing    map[string]string `json:"existingTranslations,omitempty"`
	Plural      *batchPlural      `json:"plural,omitempty"`
	Unformatted bool              `json:"percentSignsAreLiteral,omitempty"`
}

type batchPlural struct {
	ResponseFormat string            `json:"responseFormat"`
	SourceForms    map[string]string `json:"sourceForms,omitempty"`
}

// BuildBatchPrompt asks for the translations of several strings at once. All
// items must share platform, source language, target language and options.
// The answer is a JSON object keyed by the entry ids "1" … "n"; each value has
// the same shape a single-string response would have.
func BuildBatchPrompt(items []analyze.Missing, opts Options) string {
	first := items[0]
	platform := "iOS"
	if first.Platform == analyze.PlatformAndroid {
		platform = "Android"
	}
	lang := first.TargetLanguage

	var b strings.Builder
	fmt.Fprintf(&b, "You are a professional translator specializing in %s app localization.\n\n", platform)
	fmt.Fprintf(&b, "TASK: Translate each of the following %s app strings to %s.\n", platform, lang)
	if first.Platform == analyze.PlatformAndroid {
		b.WriteString("\nPLATFORM: Android XML string resources. Return literal text; XML and Android escaping are handled by xlocal. Preserve Java Formatter placeholders, not Foundation placeholders.")
		b.WriteString("\nSOURCE LANGUAGE: " + first.SourceLanguage + "\n")
	}

	if len(opts.UntranslatableWords) > 0 {
		b.WriteString("\nWORDS THAT MUST NOT BE TRANSLATED (brand names and product terms, keep them EXACTLY as written):\n")
		for _, word := range opts.UntranslatableWords {
			b.WriteString("- " + word + "\n")
		}
	}
	if isFormal(lang, opts.FormalLanguages) {
		fmt.Fprintf(&b, "\nFORMALITY: Use FORMAL address (Sie/Vous) when referring to the user in %s.\n", strings.ToUpper(lang))
	} else {
		fmt.Fprintf(&b, "\nFORMALITY: Use INFORMAL address (du/tu) when referring to the user in %s.\n", strings.ToUpper(lang))
	}

	b.WriteString(`
INSTRUCTIONS:
- Translate every entry on its own; "key", "comment" and "existingTranslations" are context for that entry only
- Preserve the source format specifiers, including their types and argument positions
- Do not add line breaks that the source text does not have
- Follow the capitalization patterns of the existing translations; single words in UI contexts typically start with a capital letter
- Keep the tone friendly and concise, so the text fits a mobile UI
- Use native, natural expressions; for buttons use action-oriented language
- "percentSignsAreLiteral" means percent signs are plain text, not format arguments
`)

	entries := make([]batchEntry, len(items))
	hasPlural := false
	for i, m := range items {
		e := batchEntry{ID: fmt.Sprint(i + 1), Key: m.Key, Text: m.SourceText, Comment: m.Comment, Existing: m.Existing, Unformatted: m.AndroidUnformatted}
		if m.IsPlural {
			hasPlural = true
			categories, _ := PluralCategoriesFor(m)
			forms := make([]string, len(categories))
			for n, category := range categories {
				forms[n] = fmt.Sprintf("%s: [%s form]", category, category)
			}
			e.Plural = &batchPlural{ResponseFormat: strings.Join(forms, " | "), SourceForms: m.SourcePluralForms}
		}
		entries[i] = e
	}
	if hasPlural {
		b.WriteString(`
PLURAL ENTRIES (those with "plural"):
- The value is a single line in exactly the entry's "responseFormat", with every category listed there
- Keep the source number's format specifier and argument position; do not substitute a different integer type or invent a placeholder
- A form may omit the number only when the source forms do so and it is valid for every number in the category; never replace the variable number with a fixed or spelled-out numeral
`)
	}

	data, _ := json.MarshalIndent(entries, "", " ")
	b.WriteString("\nENTRIES:\n")
	b.Write(data)
	b.WriteString("\n\nRESPONSE: Only a JSON object that maps every id to its translation as a string, for example {\"1\": \"…\", \"2\": \"…\"}. No explanations, no code fences.")
	return b.String()
}

// parseBatchResponse extracts the id → translation object, tolerating code
// fences or stray text around it. Non-string values are ignored.
func parseBatchResponse(raw string) (map[string]string, error) {
	start, end := strings.Index(raw, "{"), strings.LastIndex(raw, "}")
	if start < 0 || end < start {
		return nil, fmt.Errorf("batch response contains no JSON object")
	}
	var values map[string]any
	if err := json.Unmarshal([]byte(raw[start:end+1]), &values); err != nil {
		return nil, fmt.Errorf("batch response is not valid JSON: %w", err)
	}
	out := make(map[string]string, len(values))
	for id, v := range values {
		if s, ok := v.(string); ok {
			out[id] = s
		}
	}
	return out, nil
}

// batchAttempts is how often strings are asked for as a batch before falling
// back to one call per string.
const batchAttempts = 2

// TranslateChunk translates the items of one chunk with as few model calls as
// possible. Entries that are missing or fail validation are asked for again,
// and finally one by one through single. If a call itself fails (signed out,
// usage limit, timeout), the remaining items carry that error and no further
// calls are made. Results are in item order.
func TranslateChunk(ctx context.Context, client Completer, items []analyze.Missing, opts Options, single TranslateFunc) []Result {
	results := make([]Result, len(items))
	open := make([]int, len(items))
	for i, m := range items {
		results[i] = Result{Missing: m}
		open[i] = i
	}

	for attempt := 0; attempt < batchAttempts && len(open) > 1; attempt++ {
		if err := ctx.Err(); err != nil {
			return failOpen(results, open, err)
		}
		asked := make([]analyze.Missing, len(open))
		for n, i := range open {
			asked[n] = items[i]
		}
		raw, err := client.Complete(ctx, BuildBatchPrompt(asked, opts))
		if err != nil {
			return failOpen(results, open, err)
		}
		values, err := parseBatchResponse(raw)
		if err != nil {
			continue
		}
		var rest []int
		for n, i := range open {
			value := strings.TrimSpace(values[fmt.Sprint(n+1)])
			if value == "" || ValidateTranslation(value, items[i]) != nil {
				rest = append(rest, i)
				continue
			}
			results[i].Translation = value
		}
		open = rest
	}

	for _, i := range open {
		if err := ctx.Err(); err != nil {
			results[i].Err = err
			continue
		}
		results[i].Translation, results[i].Err = single(ctx, items[i])
	}
	return results
}

func failOpen(results []Result, open []int, err error) []Result {
	for _, i := range open {
		results[i].Err = err
	}
	return results
}

// Chunks groups item indexes that can share a prompt (same group key) into
// chunks of at most size, keeping the input order within a group.
func Chunks(indexes []int, size int, group func(i int) string) [][]int {
	if size < 1 {
		size = DefaultChunkSize
	}
	var order []string
	grouped := map[string][]int{}
	for _, i := range indexes {
		k := group(i)
		if _, ok := grouped[k]; !ok {
			order = append(order, k)
		}
		grouped[k] = append(grouped[k], i)
	}
	var chunks [][]int
	for _, k := range order {
		chunks = slices.AppendSeq(chunks, slices.Chunk(grouped[k], size))
	}
	return chunks
}

// RunChunks processes n chunks with up to concurrency parallel workers and
// calls onDone serially as each one finishes.
func RunChunks(n, concurrency int, process func(chunk int) []Result, onDone func(chunk int, results []Result)) {
	jobs := make(chan int)
	var mu sync.Mutex
	var wg sync.WaitGroup
	for w := 0; w < max(concurrency, 1); w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for c := range jobs {
				results := process(c)
				mu.Lock()
				onDone(c, results)
				mu.Unlock()
			}
		}()
	}
	for c := 0; c < n; c++ {
		jobs <- c
	}
	close(jobs)
	wg.Wait()
}
