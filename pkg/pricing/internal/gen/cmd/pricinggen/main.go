package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/pricing"
	"github.com/GoogleCloudPlatform/scion/pkg/pricing/internal/gen"
)

var githubRawSHAPattern = regexp.MustCompile(`raw\.githubusercontent\.com/[^/]+/[^/]+/([0-9a-f]{40})/`)

func main() {
	var (
		input        = flag.String("input", "", "path or HTTP(S) URL to LiteLLM model_prices_and_context_window.json (required)")
		output       = flag.String("output", "catalog.json", "output path for generated pricing catalog JSON")
		previous     = flag.String("previous", "", "path to previous catalog.json for effective-dated history merge (defaults to -output if it exists; pass -previous='' to start fresh)")
		commitSHA    = flag.String("commit", "", "LiteLLM source commit SHA (auto-detected if input is a pinned raw.githubusercontent.com URL)")
		retrievedAt  = flag.String("retrieved-at", "", "UTC retrieval date YYYY-MM-DD (defaults to today UTC)")
		transitionAt = flag.String("transition-at", "", "RFC3339 UTC timestamp for price changes when merging with -previous (defaults to <retrieved-at>T00:00:00Z)")
	)
	flag.Parse()

	previousSet := false
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "previous" {
			previousSet = true
		}
	})

	if strings.TrimSpace(*input) == "" {
		fmt.Fprintln(os.Stderr, "error: -input is required (local file path or HTTP(S) URL)")
		os.Exit(2)
	}

	sha := strings.TrimSpace(*commitSHA)
	if sha == "" {
		if m := githubRawSHAPattern.FindStringSubmatch(*input); m != nil {
			sha = m[1]
		}
	}
	if sha == "" {
		fmt.Fprintln(os.Stderr, "error: -commit is required when not inferable from -input URL")
		os.Exit(2)
	}

	retrieved := strings.TrimSpace(*retrievedAt)
	if retrieved == "" {
		retrieved = time.Now().UTC().Format("2006-01-02")
	}

	prevCatalog, err := loadPreviousCatalog(*previous, previousSet, *output)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error loading previous catalog: %v\n", err)
		os.Exit(1)
	}

	data, err := readInput(*input)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error reading input: %v\n", err)
		os.Exit(1)
	}

	cat, err := gen.Generate(data, gen.Options{
		CommitSHA:    sha,
		RetrievedAt:  retrieved,
		Previous:     prevCatalog,
		TransitionAt: *transitionAt,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "error generating catalog: %v\n", err)
		os.Exit(1)
	}

	outBytes, err := gen.MarshalCatalog(cat)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error marshaling catalog: %v\n", err)
		os.Exit(1)
	}

	if err := os.WriteFile(*output, outBytes, 0o644); err != nil {
		fmt.Fprintf(os.Stderr, "error writing %s: %v\n", *output, err)
		os.Exit(1)
	}

	fmt.Fprintf(os.Stderr, "wrote %s (%d price rows, %d aliases, %d unpriceable models)\n",
		*output, len(cat.Prices), len(cat.ModelAliases), len(cat.UnpriceableModels))
}

func loadPreviousCatalog(prevFlag string, prevFlagSet bool, outputPath string) (*pricing.Catalog, error) {
	path := strings.TrimSpace(prevFlag)
	if prevFlagSet {
		if path == "" {
			return nil, nil
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		return pricing.ParseCatalog(raw)
	}

	// Default: merge with existing output file if present.
	raw, err := os.ReadFile(outputPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	return pricing.ParseCatalog(raw)
}

func readInput(src string) ([]byte, error) {
	if strings.HasPrefix(src, "http://") || strings.HasPrefix(src, "https://") {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, src, nil)
		if err != nil {
			return nil, err
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return nil, err
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("HTTP %d fetching %s", resp.StatusCode, src)
		}
		return io.ReadAll(resp.Body)
	}
	return os.ReadFile(src)
}
