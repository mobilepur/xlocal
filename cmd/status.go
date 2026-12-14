package cmd

import (
	"encoding/json"
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"github.com/MobilePur/xlocal/internal/analyze"
	"github.com/MobilePur/xlocal/internal/ui"
)

var flagJSON bool

var statusCmd = &cobra.Command{
	Use:   "status",
	Short: "Show the translation status of all catalogs (read-only, no API key needed)",
	RunE: func(cmd *cobra.Command, args []string) error {
		pc, err := resolveProject()
		if err != nil {
			return err
		}

		reports, err := analyzeProject(pc)
		if err != nil {
			return err
		}
		plan, err := planReferenceCopies(pc)
		if err != nil {
			return err
		}
		reports = plan.withoutCopied(reports)

		if flagJSON {
			return printStatusJSON(reports, plan, pc)
		}

		fmt.Println(ui.Dim.Render("Project: " + pc.Root))
		printStatus(reports, pc.Root)
		printReferencePlan(plan, pc.Root, false)

		total := 0
		for _, r := range reports {
			total += len(r.Missing)
		}
		if total == 0 && len(plan.Copies) == 0 {
			fmt.Println("\n" + ui.Success.Render("✓ All supported translations are complete!"))
		} else if total == 0 {
			fmt.Printf("\n%s\n", ui.Warn.Render(fmt.Sprintf("%d translations to copy from reference catalogs — run xlocal to copy them.", len(plan.Copies))))
		} else {
			fmt.Printf("\n%s\n", ui.Warn.Render(fmt.Sprintf("%d translations missing — run xlocal to translate them.", total)))
		}
		return nil
	},
}

type statusJSONFile struct {
	Path         string         `json:"path"`
	TotalStrings int            `json:"totalStrings"`
	Missing      int            `json:"missing"`
	PerLanguage  map[string]int `json:"perLanguage"`
	// FromReference counts translations copied from reference catalogs
	// instead of a model; Replacing those that overwrite a differing one.
	FromReference int      `json:"fromReference,omitempty"`
	Replacing     int      `json:"replacing,omitempty"`
	Warnings      []string `json:"warnings,omitempty"`
}

func printStatusJSON(reports []*analyze.Report, plan *referencePlan, pc *projectContext) error {
	files := make([]statusJSONFile, 0, len(reports))
	for _, r := range reports {
		fromReference, replacing := 0, 0
		for _, c := range plan.Copies {
			if c.FilePath == r.FilePath {
				fromReference++
				if c.Previous != "" {
					replacing++
				}
			}
		}
		perLanguage := map[string]int{}
		for _, m := range r.Missing {
			perLanguage[m.TargetLanguage]++
		}
		files = append(files, statusJSONFile{
			Path:          displayPath(pc.Root, r.FilePath),
			TotalStrings:  r.TotalStrings,
			Missing:       len(r.Missing),
			PerLanguage:   perLanguage,
			Warnings:      r.Warnings,
			FromReference: fromReference,
			Replacing:     replacing,
		})
	}

	encoder := json.NewEncoder(os.Stdout)
	encoder.SetIndent("", "  ")
	return encoder.Encode(map[string]interface{}{
		"root":  pc.Root,
		"files": files,
	})
}

func init() {
	statusCmd.Flags().BoolVar(&flagJSON, "json", false, "machine-readable output")
	rootCmd.AddCommand(statusCmd)
}
