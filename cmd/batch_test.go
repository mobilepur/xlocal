package cmd

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/MobilePur/xlocal/internal/analyze"
	"github.com/MobilePur/xlocal/internal/llm"
	"github.com/MobilePur/xlocal/internal/translate"
)

type fakeCLI struct {
	mu      sync.Mutex
	batched int
	singles int
}

func (f *fakeCLI) BatchesStrings() {}

func (f *fakeCLI) Complete(_ context.Context, prompt string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !strings.Contains(prompt, "ENTRIES:") {
		f.singles++
		return "einzeln", nil
	}
	f.batched++
	return `{"1":"eins","2":"zwei"}`, nil
}

func TestRunTranslationsChunksCLIItemsAndKeepsOrder(t *testing.T) {
	batch := []analyze.Missing{
		{Key: "a", SourceText: "One", TargetLanguage: "de"},
		{Key: "symbols", SourceText: "%@ → %@", TargetLanguage: "de"},
		{Key: "b", SourceText: "Two", TargetLanguage: "de"},
		{Key: "c", SourceText: "One", TargetLanguage: "fr"},
		{Key: "d", SourceText: "Two", TargetLanguage: "fr"},
	}
	run := func(opts translate.Options) (*fakeCLI, []string) {
		client := &fakeCLI{}
		results := runTranslations(context.Background(), func(string) llm.Completer { return client }, batch, func(string) translate.Options { return opts })
		var out []string
		for _, r := range results {
			out = append(out, r.Missing.Key+"="+r.Translation)
		}
		return client, out
	}

	client, out := run(translate.Options{})
	if client.batched != 2 || client.singles != 0 {
		t.Errorf("batched %d, singles %d; want one call per language", client.batched, client.singles)
	}
	want := "a=eins symbols=%@ → %@ b=zwei c=eins d=zwei"
	if got := strings.Join(out, " "); got != want {
		t.Errorf("results = %q, want %q", got, want)
	}

	for name, opts := range map[string]translate.Options{
		"chunk size 1":  {ChunkSize: 1},
		"custom prompt": {Template: "Translate {SOURCE_TEXT}"},
	} {
		client, _ := run(opts)
		if client.batched != 0 || client.singles != 4 {
			t.Errorf("%s: batched %d, singles %d; want single calls", name, client.batched, client.singles)
		}
	}
}
