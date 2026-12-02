package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/pricing/internal/gen"
)

var githubRawSHAPattern = regexp.MustCompile(`raw\.githubusercontent\.com/[^/]+/[^/]+/([0-9a-f]{40})/`)

func main() {
	var (
		input        = flag.String("input", "", "path or HTTP(S) URL to LiteLLM model_prices_and_context_window.json (required)")
		snapshotsDir = flag.String("snapshots-dir", "pkg/pricing/snapshots", "directory where immutable <YYYY-MM-DD>.json snapshots are stored")
		date         = flag.String("date", "", "effective date YYYY-MM-DD for the new snapshot (defaults to -retrieved-at)")
		commitSHA    = flag.String("commit", "", "LiteLLM source commit SHA (auto-detected if input is a pinned raw.githubusercontent.com URL)")
		retrievedAt  = flag.String("retrieved-at", "", "UTC retrieval date YYYY-MM-DD (defaults to today UTC)")
	)
	flag.Parse()

	if strings.TrimSpace(*input) == "" {
		fmt.Fprintln(os.Stderr, "error: -input is required (local file path or HTTP(S) URL)")
		os.Exit(2)
	}

	sha, err := resolveCommitSHA(*input, *commitSHA)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(2)
	}

	retrieved := strings.TrimSpace(*retrievedAt)
	if retrieved == "" {
		retrieved = time.Now().UTC().Format("2006-01-02")
	}
	effDate := strings.TrimSpace(*date)
	if effDate == "" {
		effDate = retrieved
	}

	data, err := readInput(*input)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error reading input: %v\n", err)
		os.Exit(1)
	}

	snap, err := gen.Generate(data, gen.Options{
		CommitSHA:     sha,
		RetrievedAt:   retrieved,
		EffectiveDate: effDate,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "error generating snapshot: %v\n", err)
		os.Exit(1)
	}

	outPath, err := gen.WriteSnapshot(*snapshotsDir, snap)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error writing snapshot: %v\n", err)
		os.Exit(1)
	}

	fmt.Fprintf(os.Stderr, "wrote %s (%d price rows, %d aliases, %d unpriceable models)\n",
		outPath, len(snap.Prices), len(snap.ModelAliases), len(snap.UnpriceableModels))
}

func resolveCommitSHA(input, commitFlag string) (string, error) {
	flagSHA := strings.TrimSpace(commitFlag)
	var urlSHA string
	if m := githubRawSHAPattern.FindStringSubmatch(input); m != nil {
		urlSHA = m[1]
	}
	if flagSHA != "" && urlSHA != "" && !strings.EqualFold(flagSHA, urlSHA) {
		return "", fmt.Errorf("-commit %q disagrees with pinned URL commit SHA %q", flagSHA, urlSHA)
	}
	if flagSHA != "" {
		return flagSHA, nil
	}
	if urlSHA != "" {
		return urlSHA, nil
	}
	return "", fmt.Errorf("-commit is required when not inferable from -input URL")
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
