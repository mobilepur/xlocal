package translate

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/MobilePur/xlocal/internal/analyze"
)

type scripted struct {
	responses []string
	err       error
	prompts   []string
}

func (s *scripted) Complete(_ context.Context, prompt string) (string, error) {
	s.prompts = append(s.prompts, prompt)
	if s.err != nil {
		return "", s.err
	}
	if len(s.prompts) > len(s.responses) {
		return "", fmt.Errorf("unexpected call %d", len(s.prompts))
	}
	return s.responses[len(s.prompts)-1], nil
}

func noSingle(t *testing.T) TranslateFunc {
	return func(_ context.Context, m analyze.Missing) (string, error) {
		t.Errorf("unexpected single call for %s", m.Key)
		return "", nil
	}
}

func chunkItems() []analyze.Missing {
	return []analyze.Missing{
		{Key: "save", SourceText: "Save", TargetLanguage: "de", Comment: "button"},
		{Key: "hello", SourceText: "Hello %@", TargetLanguage: "de"},
		{Key: "files", SourceText: "%lld files", TargetLanguage: "de", IsPlural: true},
	}
}

func translations(results []Result) []string {
	out := make([]string, len(results))
	for i, r := range results {
		out[i] = r.Translation
		if r.Err != nil {
			out[i] = "error: " + r.Err.Error()
		}
	}
	return out
}

var allThree = []string{"Speichern", "Hallo %@", "one: %lld Datei | other: %lld Dateien"}

func TestTranslateChunkUsesOneCall(t *testing.T) {
	client := &scripted{responses: []string{"```json\n{\"1\":\"Speichern\",\"2\":\"Hallo %@\",\"3\":\"one: %lld Datei | other: %lld Dateien\"}\n```"}}
	got := TranslateChunk(context.Background(), client, chunkItems(), Options{UntranslatableWords: []string{"Acme"}}, noSingle(t))
	if !reflect.DeepEqual(translations(got), allThree) {
		t.Errorf("got %q", translations(got))
	}
	for _, want := range []string{`"key": "save"`, `"comment": "button"`, "- Acme", "INFORMAL", "one: [one form] | other: [other form]"} {
		if !strings.Contains(client.prompts[0], want) {
			t.Errorf("prompt lacks %q", want)
		}
	}
}

func TestTranslateChunkAsksAgainOnlyForBadEntries(t *testing.T) {
	// "2" loses its placeholder, "3" is missing.
	client := &scripted{responses: []string{
		`{"1":"Speichern","2":"Hallo"}`,
		`{"1":"Hallo %@","2":"one: %lld Datei | other: %lld Dateien"}`,
	}}
	got := TranslateChunk(context.Background(), client, chunkItems(), Options{}, noSingle(t))
	if !reflect.DeepEqual(translations(got), allThree) {
		t.Errorf("got %q", translations(got))
	}
	if strings.Contains(client.prompts[1], `"key": "save"`) {
		t.Error("the retry must not ask for strings that already succeeded")
	}
}

func TestTranslateChunkFallsBackToSingleCalls(t *testing.T) {
	client := &scripted{responses: []string{"sorry, no JSON", "{broken"}}
	var singles []string
	got := TranslateChunk(context.Background(), client, chunkItems(), Options{}, func(_ context.Context, m analyze.Missing) (string, error) {
		singles = append(singles, m.Key)
		return "single " + m.Key, nil
	})
	if len(client.prompts) != batchAttempts || !reflect.DeepEqual(singles, []string{"save", "hello", "files"}) {
		t.Errorf("batch calls %d, singles %v", len(client.prompts), singles)
	}
	if got[0].Translation != "single save" {
		t.Errorf("got %q", translations(got))
	}
}

func TestTranslateChunkStopsWhenTheCallFails(t *testing.T) {
	client := &scripted{err: errors.New("usage limit reached")}
	got := TranslateChunk(context.Background(), client, chunkItems(), Options{}, noSingle(t))
	if len(client.prompts) != 1 {
		t.Errorf("%d calls, want 1", len(client.prompts))
	}
	for _, r := range got {
		if r.Err == nil || r.Missing.Key == "" {
			t.Errorf("result %+v must keep the item and the error", r)
		}
	}
}

func TestTranslateChunkCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for _, r := range TranslateChunk(ctx, &scripted{}, chunkItems(), Options{}, noSingle(t)) {
		if !errors.Is(r.Err, context.Canceled) {
			t.Errorf("err = %v", r.Err)
		}
	}
}

func TestChunks(t *testing.T) {
	lang := []string{"de", "fr", "de", "de", "fr"}
	got := Chunks([]int{0, 1, 2, 3, 4}, 2, func(i int) string { return lang[i] })
	want := [][]int{{0, 2}, {3}, {1, 4}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}
