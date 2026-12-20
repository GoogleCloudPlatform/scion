package cmd

// The scion-hub Helm chart's claims about the hub, re-derived from the hub.
//
// WHY THIS FILE IS IN THE REPOSITORY AND NOT UNDER deploy/helm/. Two reasons,
// and only the second one is interesting.
//
// The mechanical reason: validateHostedHAPreflight, isHADeployment, hostedMode
// and enableHub are unexported, so a driver for them lives in package cmd or
// nowhere.
//
// The reason that matters: the chart's prose carried a list of eight preflight
// gates, written down three times - in templates/_helpers.tpl, in
// templates/NOTES.txt, and as the literal 8 in tests/render-guards.sh. The
// three agreed with each other and with nothing in the hub. gd-p1-rev then
// walked the same preflight and got NINE, because their walk supplied a
// malformed IAP audience where mine supplied a well-formed one, and the format
// check is a separate gate. The guard could not see the disagreement, because
// the guard and the claim shared the constant.
//
// So the list is not written down any more. It is DERIVED, here, by driving the
// real preflight over the settings.yaml the chart actually renders - pulled out
// of the chart's own committed golden files - and written to
// deploy/helm/scion-hub/hack/ha-gates.txt. The chart's shell suite checks its
// prose against that artifact. When Cloud SQL lands and renders
// server.database.url, this walk returns one fewer gate on its own and there is
// no constant for anyone to decrement.
//
// THE WALK'S OUTPUT IS A FUNCTION OF WHAT THE WALK SUPPLIES. That is the whole
// lesson of the eight-versus-nine, so every step below records the value it
// supplied, and an arm that cannot construct the next input says so rather than
// reporting a shorter list. "The probe ran out of moves" and "the hub ran out
// of gates" are different outcomes and a bare count cannot tell them apart.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hub"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	_ "modernc.org/sqlite"
)

var updateChartContract = flag.Bool("update-chart-contract", false,
	"rewrite deploy/helm/scion-hub/hack/ha-gates.txt from this run")

// chartDir is the chart root, relative to this package's directory.
const chartDir = "../deploy/helm/scion-hub"

// gatesArtifact is the derived list the chart's prose is checked against.
const gatesArtifact = chartDir + "/hack/ha-gates.txt"

// audienceWellFormed is a Cloud Run IAP audience in the shape
// isSupportedIAPAudience accepts. The walk offers it only if the hub asks for
// an audience.
//
// THERE USED TO BE A SECOND, MALFORMED-AUDIENCE ARM. It existed to reach the
// format gate. The chart now renders an audience on every proxy shape and
// refuses an HA render whose audience the format gate would refuse, so the hub
// never asks this walk for one and the two arms were byte-identical. The format
// gate is covered instead by TestHelmChartIAPAudiencePattern, which checks the
// chart's audience patterns against isSupportedIAPAudience directly.
const audienceWellFormed = "/projects/1/locations/us-central1/services/hub"

// supplier grants exactly the thing one gate asked for, and reports what it
// granted. A supplier that returns ok=false has hit the probe's limit, not the
// hub's, and the walk records that distinction rather than silently stopping.
type supplier func(cfg *config.GlobalConfig, msg string) (granted string, ok bool)

// gateSupplier builds the supply table. audience is a parameter and not a
// constant precisely because the count depends on it.
func gateSupplier(t *testing.T, audience string) supplier {
	// audienceTried guards against a walk that supplies a value the gate
	// rejects and then supplies it again forever.
	audienceTried := false
	return func(cfg *config.GlobalConfig, msg string) (string, bool) {
		switch {
		case strings.Contains(msg, "explicit server.hub.hub_id"):
			cfg.Hub.HubID = "probe-hub"
			return `server.hub.hub_id="probe-hub"`, true
		case strings.Contains(msg, "server.database.driver=postgres"):
			cfg.Database.Driver = "postgres"
			return `server.database.driver="postgres"`, true
		case strings.Contains(msg, "server.database.url"):
			cfg.Database.URL = "postgres://probe/db"
			return `server.database.url="postgres://probe/db"`, true
		case strings.Contains(msg, "server.storage.provider=gcs or s3"):
			cfg.Storage.Provider = "gcs"
			cfg.Storage.Bucket = "probe-bucket"
			return `server.storage.provider="gcs" + bucket`, true
		case strings.Contains(msg, "durable session/signing secret"):
			// resolveSessionSecret reads this by literal os.Getenv, so the
			// grant has to be an environment variable and not a config field.
			// t.Setenv, not os.Setenv: os.Setenv leaves the variable set for
			// every test that runs after this one in package cmd, and
			// resolveSessionSecret is exactly the kind of thing another test
			// will read. t.Setenv unsets it when the test ends.
			t.Setenv("SCION_SERVER_SESSION_SECRET", "probe-secret")
			return `env SCION_SERVER_SESSION_SECRET="probe-secret"`, true
		case strings.Contains(msg, "server.auth.mode=proxy"):
			cfg.Auth.Mode = "proxy"
			return `server.auth.mode="proxy"`, true
		case strings.Contains(msg, "server.auth.proxy.provider=iap"):
			if cfg.Auth.Proxy == nil {
				cfg.Auth.Proxy = &config.ProxyAuthConfig{}
			}
			cfg.Auth.Proxy.Provider = "iap"
			return `server.auth.proxy.provider="iap"`, true
		case strings.Contains(msg, "server.auth.proxy.iap.audience"),
			strings.Contains(msg, "supported IAP audience"):
			if audienceTried {
				// THE PROBE'S LIMIT, NOT THE HUB'S. This arm has exactly one
				// audience to offer and the gate refused it. Re-offering it
				// would spin; substituting a different one would answer a
				// question this arm was not asked.
				return "", false
			}
			audienceTried = true
			if cfg.Auth.Proxy == nil {
				cfg.Auth.Proxy = &config.ProxyAuthConfig{}
			}
			if cfg.Auth.Proxy.IAP == nil {
				cfg.Auth.Proxy.IAP = &config.IAPAuthConfig{}
			}
			cfg.Auth.Proxy.IAP.Audience = audience
			return fmt.Sprintf("server.auth.proxy.iap.audience=%q", audience), true
		case strings.Contains(msg, "server.auth.transport; do not"):
			cfg.Auth.Transport = &config.TransportAuthConfig{}
			return "server.auth.transport={}", true
		case strings.Contains(msg, "server.auth.transport.mode=iap"):
			cfg.Auth.Transport.Mode = "iap"
			return `server.auth.transport.mode="iap"`, true
		case strings.Contains(msg, "server.auth.transport.oidc_audience"):
			cfg.Auth.Transport.OIDCAudience = "probe-client-id"
			return `server.auth.transport.oidc_audience="probe-client-id"`, true
		case strings.Contains(msg, "server.auth.transport.platform_auth_sa"):
			cfg.Auth.Transport.PlatformAuthSA = "probe@example.iam.gserviceaccount.com"
			return `server.auth.transport.platform_auth_sa="probe@..."`, true
		}
		return "", false
	}
}

// authoredProxyGates is the gate list for the proxy limb under a WELL-FORMED
// audience, written by hand.
//
// WHY AN AUTHORED LIST SURVIVES IN A FILE WHOSE POINT IS TO DERIVE ONE. A
// derivation that only reports what the hub said leaves no proposition the
// world can falsify: if the preflight silently loses a gate, the walk reports
// one fewer gate and the artifact is regenerated to agree. Deriving removes
// forty-four unsourced copies of a constant; it does not remove the need for
// one. This is that one, and it is the only authored gate list in the tree.
//
// PROVENANCE, so nobody reads the pair as two witnesses. This list was produced
// by running the walk and writing down what it said - on 2026-08-17, against
// cmd/server_foreground.go as of 2a82b354. It is a DRIFT TRIPWIRE and it is NOT
// independent evidence: it inherits whatever the walk was wrong about that day.
// Reproduce with:
//
//	go test ./cmd -run TestHelmChartHAGateWalk -update-chart-contract
//
// THE NAMES AND NOT THE COUNT. A count is satisfied by the right number of the
// wrong gates, and a gate added and a gate removed in one commit is a net-zero
// count and a real defect. The count falls out of the names.
//
// CONTROLS RUN AGAINST THIS PAIR on 2026-08-17, all four red, none silent:
//
//	seeded  drop "server.auth.transport.oidc_audience"     -> named as unlisted
//	seeded  add  "server.auth.invented_gate"               -> named as unrefused
//	seeded  rename provider -> providers (NET-ZERO COUNT)  -> both sides named
//	apparatus  never capture the canonical arm             -> "compared against
//	                                                          nothing"
//
// The third is the one a wantGates literal would have passed.
var authoredProxyGates = []string{
	// server.database.url headed this list until the Cloud SQL phase, and the
	// six IAP/transport gates followed the session secret until the chart
	// modelled auth.proxy and auth.transport. Each was removed because THIS
	// TRIPWIRE WENT RED AND NAMED IT - "gates the authored list names and the
	// hub no longer refuses on: [...]" - not because an author decided a phase
	// had landed it. That is the intended direction of travel: the chart
	// renders a value, the hub stops objecting, the authored list is corrected
	// by the object it is a tripwire for.
	"", // the durable session/signing secret: a prose gate, it names no key
}

// TestHelmChartHAGateWalk derives the gate list and compares it to the
// committed artifact. Run with -update-chart-contract to rewrite the artifact.
func TestHelmChartHAGateWalk(t *testing.T) {
	// THE REGRESSION GUARD FOR THE SAVE/RESTORE IN walkOne, AND IT IS REGISTERED
	// HERE RATHER THAN AS A SEPARATE TEST ON PURPOSE. A test that reads these
	// globals and asserts they are false only detects the leak if the go test
	// runner happens to schedule it after this one, and ordering across files in
	// a package is not a thing to build a guard on. Cleanups run LIFO, so this
	// one - registered before any walkOne runs - runs AFTER every restore
	// walkOne stacks up, which is precisely when the question is meaningful.
	//
	// Positive control, run by hand at 36a3fead by gd-p1-rev and re-run here:
	// delete the two restore lines in walkOne and this fires with
	// hostedMode=true enableHub=true.
	entryHosted, entryHub := hostedMode, enableHub
	entrySecret, entrySecretSet := os.LookupEnv("SCION_SERVER_SESSION_SECRET")
	t.Cleanup(func() {
		if hostedMode != entryHosted || enableHub != entryHub {
			t.Errorf("this test leaked package-level state: hostedMode %v -> %v, enableHub %v -> %v. walkOne sets both and must restore both, or the next test in package cmd inherits a mode it never asked for.",
				entryHosted, hostedMode, entryHub, enableHub)
		}
		// The third global this test writes is not a variable in the package, it
		// is the process environment: gateSupplier grants the durable-session
		// gate the only way resolveSessionSecret can see it, an env var.
		//
		// WHAT THIS ROW ACTUALLY PINS, MEASURED RATHER THAN ASSUMED. I first
		// wrote it as "gateSupplier must use t.Setenv, never os.Setenv" and that
		// message was a diagnosis this assertion cannot make:
		//
		// I published a THREE-cell matrix here and concluded from it that this row
		// is "NOT the guard for the t.Setenv change". gd-p1-rev ran the FOURTH
		// cell (OP-6, round 5) and the conclusion does not survive it:
		//
		//   t.Setenv,  loop intact   (committed)   pass   env limb -
		//   os.Setenv, loop intact                 pass   env limb silent
		//   t.Setenv,  loop REMOVED                fail   env limb silent
		//   os.Setenv, loop REMOVED                fail   env limb FIRES
		//
		// Rows 3 and 4 differ in exactly one token and this limb is the only
		// thing that separates them. SO IT IS THE GUARD FOR THE t.Setenv CHANGE,
		// conditional on the unset loop being gone - which is precisely the
		// future the paragraph below anticipates. The guard is on the END STATE,
		// "the walk leaves no session secret behind", and two mechanisms deliver
		// it today: t.Setenv's restore and walkOne clearing the variable per arm.
		// While the loop is present this limb is MASKED; when someone decides the
		// loop is redundant it becomes the discriminator.
		//
		// DO NOT DELETE IT ON THE STRENGTH OF ROW 2. A limb that is silent only
		// because a second mechanism is doing the work is not a limb that does
		// nothing.
		//
		// AND THE BOUND, which is gd-p1-rev's and cuts against the row: rows 3
		// and 4 ALSO fail the golden comparison, because removing the per-arm
		// unset loop changes the derived gate list. There is no configuration of
		// this file in which this limb is the ONLY thing red. That does not make
		// it useless; it does bound what it can prove on its own.
		gotSecret, gotSet := os.LookupEnv("SCION_SERVER_SESSION_SECRET")
		if gotSet != entrySecretSet || gotSecret != entrySecret {
			t.Errorf("this test left SCION_SERVER_SESSION_SECRET behind: set=%v value=%q on entry, set=%v value=%q on exit. Both the per-arm unset loop in walkOne and gateSupplier's t.Setenv have to be gone for this to fire, so check both.",
				entrySecretSet, entrySecret, gotSet, gotSecret)
		}
	})

	goldens, err := filepath.Glob(chartDir + "/golden/*.yaml")
	if err != nil {
		t.Fatal(err)
	}
	// THE DENOMINATOR. A glob that silently returns two files would produce a
	// shorter artifact that still round-trips against itself.
	if len(goldens) != 6 {
		t.Fatalf("expected 6 chart goldens, found %d (%v). The walk's corpus is the chart's golden set; if that set changed, this number changes with it in the same commit.",
			len(goldens), goldens)
	}
	sort.Strings(goldens)

	var b strings.Builder
	b.WriteString("# DERIVED, not written. Regenerate with:\n")
	b.WriteString("#   go test ./cmd -run TestHelmChartHAGateWalk -update-chart-contract\n")
	b.WriteString("#\n")
	b.WriteString("# Each arm loads the settings.yaml the chart renders - taken from the\n")
	b.WriteString("# golden named in the header - through the real config.LoadGlobalConfig,\n")
	b.WriteString("# then drives the real validateHostedHAPreflight, satisfying one gate at a\n")
	b.WriteString("# time because the preflight returns on first failure.\n")
	b.WriteString("#\n")
	b.WriteString("# THE COUNT DEPENDS ON WHAT THE ARM SUPPLIES. Each step records its grant.\n")
	b.WriteString("# The arm's audience is offered only if the hub asks for one. The chart's\n")
	b.WriteString("# proxy shapes all render one, so the audience format gate is checked by\n")
	b.WriteString("# TestHelmChartIAPAudiencePattern rather than by a malformed-audience arm.\n")
	b.WriteString("#\n")
	b.WriteString("# CORPUS BINDING. This walk reads the committed goldens, so on its own it\n")
	b.WriteString("# measures the goldens and not the chart. The digests below close that gap\n")
	b.WriteString("# from the other end: hack/verify.sh proves the goldens are a current render\n")
	b.WriteString("# and then checks these digests against the files it just proved, so a walk\n")
	b.WriteString("# taken over a stale golden cannot be presented as a walk over the chart.\n")
	b.WriteString("# Neither half is sufficient alone and the shell step names the other.\n")
	b.WriteString("#\n")
	b.WriteString("# GOLDEN DIGESTS (sha256, as walked)\n")
	for _, g := range goldens {
		raw, err := os.ReadFile(g)
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(raw)
		fmt.Fprintf(&b, "#   %-24s %s\n", filepath.Base(g), hex.EncodeToString(sum[:]))
	}

	totalRefusals := 0
	var derivedProxyGates []string
	proxyArmWalked := false
	for _, g := range goldens {
		settings, err := settingsFromGolden(g)
		if err != nil {
			// A golden with no rendered settings.yaml is a real chart shape
			// (config.existingSecret renders none), and it is a distinct
			// outcome from a walk that found nothing to refuse.
			fmt.Fprintf(&b, "\n===== %s\nNO RENDERED settings.yaml: %v\n", filepath.Base(g), err)
			continue
		}
		for _, arm := range []struct{ label, audience string }{
			{"audience well-formed", audienceWellFormed},
		} {
			fmt.Fprintf(&b, "\n===== %s [%s = %q]\n", filepath.Base(g), arm.label, arm.audience)
			n, keys := walkOne(t, &b, settings, gateSupplier(t, arm.audience))
			totalRefusals += n
			if filepath.Base(g) == "settings.yaml" && arm.audience == audienceWellFormed {
				derivedProxyGates, proxyArmWalked = keys, true
			}
		}
	}

	// THE AUTHORED LIST AGAINST THE DERIVED ONE, BOTH DIRECTIONS.
	//
	// This is the only place in the tree where a hand-written gate list still
	// exists, and it exists so that the derivation has something to disagree
	// with. Set equality, not a count: a gate added and a gate removed in the
	// same commit is a net-zero count and only the names see it.
	if !proxyArmWalked {
		t.Fatal("HARNESS ERROR: the proxy limb's well-formed-audience arm was never walked, so the authored list below was compared against nothing. THIS RUN IS NOT EVIDENCE.")
	}
	if addedGates, removedGates := symDiff(derivedProxyGates, authoredProxyGates); len(addedGates)+len(removedGates) > 0 {
		t.Errorf(`HARNESS ERROR: the hub's preflight and the authored gate list have drifted. THIS RUN IS NOT EVIDENCE ABOUT THE CHART - it is a report that the chart's premise moved.

  gates the hub now refuses on and the authored list does not name: %v
  gates the authored list names and the hub no longer refuses on: %v

If the hub changed, update authoredProxyGates AND every prose copy in the
chart, in one commit, and say in the commit message which gate moved. Do not
update the authored list alone: it is the only thing here that can contradict
the walk.`, addedGates, removedGates)
	}

	// ANTI-VACUITY. Every failure mode above - an extractor that returns
	// nothing, a HOME that resolves to a settings.yaml with no HA shape, a
	// preflight that stops running - produces an artifact full of orderly
	// TERMINATED lines that round-trips against itself forever. The number is
	// not the subject of any claim; it exists so that zero cannot pass.
	if totalRefusals == 0 {
		t.Fatal("VACUOUS: the walk recorded no refusals at all across every golden. Whatever this run measured, it was not the hub's preflight.")
	}

	got := b.String()
	if *updateChartContract {
		if err := os.WriteFile(gatesArtifact, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Logf("wrote %s", gatesArtifact)
		return
	}
	wantBytes, err := os.ReadFile(gatesArtifact)
	if err != nil {
		t.Fatalf("%v\n\nThe chart's prose is checked against this artifact, so its absence is not a passing run. Regenerate it with -update-chart-contract.", err)
	}
	if string(wantBytes) != got {
		t.Errorf("%s is stale. The hub's preflight no longer produces the committed gate list.\n\n--- committed\n%s\n--- derived now\n%s",
			gatesArtifact, string(wantBytes), got)
	}
}

// symDiff returns the members of got missing from want, and the members of want
// missing from got. Order is irrelevant to both; the empty string is a real
// member, standing for a prose gate that names no settings key.
func symDiff(got, want []string) (extra, missing []string) {
	inWant := map[string]int{}
	for _, w := range want {
		inWant[w]++
	}
	inGot := map[string]int{}
	for _, g := range got {
		inGot[g]++
	}
	for g, n := range inGot {
		if inWant[g] < n {
			extra = append(extra, fmt.Sprintf("%q", g))
		}
	}
	for w, n := range inWant {
		if inGot[w] < n {
			missing = append(missing, fmt.Sprintf("%q", w))
		}
	}
	sort.Strings(extra)
	sort.Strings(missing)
	return extra, missing
}

// walkOne drives one arm, writes its steps, and returns the number of refusals
// it saw together with the ordered gate keys it walked - the empty string for a
// prose gate that names no key. The count feeds the anti-vacuity assertion and
// is deliberately NOT written into the artifact: a count in the artifact is a
// constant again.
func walkOne(t *testing.T, b *strings.Builder, settings string, sup supplier) (int, []string) {
	t.Helper()
	// PER-ARM ISOLATION. resolveSessionSecret reads the environment, and an
	// arm that inherits the previous arm's grant comes out one gate short.
	for _, k := range []string{"SCION_SERVER_SESSION_SECRET", "SESSION_SECRET", "K_SERVICE"} {
		if err := os.Unsetenv(k); err != nil {
			t.Fatalf("could not clear %s, so this arm would inherit the previous arm's grant: %v", k, err)
		}
	}

	// HOME IS EMPTIED, AND IT IS NOT BELT-AND-BRACES. LoadGlobalConfig falls
	// back to GetGlobalDir() when its argument yields nothing, so a walk run on
	// a machine with a real ~/.scion/settings.yaml measures that file and
	// reports the result as a fact about the chart. gd-p1-rev lost a run to
	// exactly this and nearly filed a precondition failure against this chart.
	t.Setenv("HOME", t.TempDir())

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "settings.yaml"), []byte(settings), 0o600); err != nil {
		t.Fatal(err)
	}
	// The real loader, not yaml.Unmarshal: the yaml tag is hubId and the chart
	// renders hub_id, so a plain unmarshal manufactures a gate-1 failure that
	// does not exist.
	cfg, err := config.LoadGlobalConfig(dir)
	if err != nil {
		fmt.Fprintf(b, "TERMINATED loading the rendered settings.yaml: %v\n", err)
		return 0, nil
	}
	// SAVE AND RESTORE, because these two are package-level globals in cmd and
	// this walk is not the only test in the package. Without the Cleanup they
	// are still true when TestHelmChartHAGateWalk returns, and the next test
	// that reads either one inherits a state it never set. gd-p1-rev measured
	// the leak rather than predicting it: a throwaway probe reading the two
	// globals after the walk reports hostedMode=true enableHub=true without
	// these lines and false/false with them.
	//
	// walkOne is called once per (golden, audience arm), so several Cleanups
	// stack. They run LIFO, so the last one registered restores the value the
	// second-to-last saw, and the first one registered - which captured the
	// true original - runs last.
	prevHosted, prevHub := hostedMode, enableHub
	t.Cleanup(func() { hostedMode, enableHub = prevHosted, prevHub })
	hostedMode = cfg.Mode == "hosted" || cfg.Mode == "production"
	enableHub = true

	fmt.Fprintf(b, "config   mode=%q hub_id=%q driver=%q storage=%q auth.mode=%q\n",
		cfg.Mode, cfg.Hub.HubID, cfg.Database.Driver, cfg.Storage.Provider, cfg.Auth.Mode)
	fmt.Fprintf(b, "routes   isHADeployment=%v hostedHAGuardsRequired=%v\n",
		isHADeployment(cfg), hostedHAGuardsRequired(cfg))
	if !hostedHAGuardsRequired(cfg) {
		fmt.Fprintf(b, "TERMINATED no gates: the preflight does not run for this shape.\n")
		return 0, nil
	}

	n := 0
	var canon, keys []string
	// emitCanon writes the machine-readable block the chart's shell suite reads.
	// It is written on EVERY exit path, including the ones that stopped early,
	// so a truncated walk produces a short block rather than no block - an
	// absent block would make the shell's parity comparison vacuous.
	emitCanon := func() {
		fmt.Fprintf(b, "CANON BEGIN\n")
		for _, c := range canon {
			fmt.Fprintf(b, "%s\n", c)
		}
		fmt.Fprintf(b, "CANON END\n")
	}
	// The bound is generous and asserted below, so a preflight that grew a
	// cycle reports the cycle rather than hanging.
	for i := 0; i < 32; i++ {
		perr := validateHostedHAPreflight(cfg)
		if perr == nil {
			fmt.Fprintf(b, "TERMINATED the hub ran out of gates: preflight passes after %d.\n", n)
			emitCanon()
			return n, keys
		}
		n++
		msg := oneLine(perr.Error())
		k := gateKeyRE.FindString(msg)
		keys = append(keys, k)
		if k != "" {
			canon = append(canon, "KEY   "+k)
		} else {
			canon = append(canon, "PROSE "+msg)
		}
		granted, ok := sup(cfg, perr.Error())
		fmt.Fprintf(b, "%2d  %s\n", n, msg)
		if !ok {
			fmt.Fprintf(b, "TERMINATED the probe ran out of moves at gate %d. This is a LIMIT OF THIS ARM, not a\n", n)
			fmt.Fprintf(b, "           property of the hub: there may be further gates behind this one.\n")
			emitCanon()
			return n, keys
		}
		fmt.Fprintf(b, "    granted %s\n", granted)
	}
	fmt.Fprintf(b, "TERMINATED the walk hit its 32-step bound, which means the preflight is not making\n")
	fmt.Fprintf(b, "           progress under these grants.\n")
	emitCanon()
	return n, keys
}

// gateKeyRE finds the settings key a refusal names. Some gates name none - the
// session secret is delivered by environment variable and has no settings key,
// and the audience FORMAT gate objects to the value of a key it does not
// re-name - so a refusal with no match is a PROSE gate, not a parse failure.
var gateKeyRE = regexp.MustCompile(`server\.[a-z_]+(?:\.[a-z_]+)*`)

// oneLine collapses a multi-line refusal so one gate is one line. The parity
// check downstream counts lines.
func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// settingsFromGolden lifts the rendered settings.yaml out of a golden manifest
// set. The goldens are helm template output and the file lives in a Secret's
// stringData block.
func settingsFromGolden(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return settingsFromRenderedYAML(string(raw))
}

func settingsFromRenderedYAML(manifest string) (string, error) {
	normalized := strings.ReplaceAll(manifest, "\r\n", "\n")
	lines := strings.Split(normalized, "\n")
	const key = "  settings.yaml: |"
	start := -1
	for i, l := range lines {
		if l == key {
			start = i + 1
			break
		}
	}
	if start < 0 {
		return "", fmt.Errorf("no %q block in this golden", strings.TrimSpace(key))
	}
	var out []string
	for _, l := range lines[start:] {
		if l == "" {
			out = append(out, "")
			continue
		}
		if !strings.HasPrefix(l, "    ") {
			break
		}
		out = append(out, strings.TrimPrefix(l, "    "))
	}
	s := strings.Join(out, "\n")
	// NON-VACUITY. An extractor that silently returned "" would make every
	// downstream arm report "no gates" and look like good news.
	if !strings.Contains(s, "\nserver:") && !strings.HasPrefix(s, "server:") {
		return "", fmt.Errorf("extracted %d bytes with no top-level server: key; the extractor is not reading what it thinks it is", len(s))
	}
	return s, nil
}

// TestHelmChartSigningKeyContract drives the three cases values.yaml claims to
// have measured through the real hub.New.
//
// WHY IT IS HERE. The claim was true and the apparatus was not shipped:
// gd-p1-rev found that hub.New occurred exactly once in the chart's 35 files,
// inside the comment claiming to have measured it. A measurement whose
// apparatus is not in the tree is a quotation, and it goes stale with nothing
// able to notice - the same defect hack/run-all-mutations.sh was written to fix
// for the mutation table.
func TestHelmChartSigningKeyContract(t *testing.T) {
	cases := []struct {
		name           string
		requireStable  bool
		sharedSecret   string
		wantErr        bool
		wantErrContain string
	}{
		{
			name:           "required and no shared secret refuses",
			requireStable:  true,
			wantErr:        true,
			wantErrContain: "RequireStableSigningKey is set",
		},
		{
			// THE POSITIVE TWIN. Without it, a hub.New that refused for any
			// reason at all would pass the case above.
			name:          "required with a shared secret starts",
			requireStable: true,
			sharedSecret:  "a-durable-session-secret",
		},
		{
			// The shipped chart default. If this ever refuses, the chart's
			// claim that false is the survivable value is gone.
			name:          "the chart default starts",
			requireStable: false,
		},
	}
	// THE DENOMINATOR, and it fails in both directions: a case deleted here
	// makes the count short, a case added without thought makes it long.
	if len(cases) != 3 {
		t.Fatalf("this contract is three cases, found %d", len(cases))
	}
	ran := 0
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			gdir := filepath.Join(home, ".scion")
			if err := os.MkdirAll(gdir, 0o755); err != nil {
				t.Fatal(err)
			}
			cfg := &config.GlobalConfig{}
			cfg.Database.Driver = "sqlite"
			cfg.Database.URL = filepath.Join(gdir, "hub.db")
			ctx := context.Background()
			s, entClient, err := initStore(ctx, cfg)
			if err != nil {
				t.Fatalf("initStore: %v", err)
			}
			if entClient != nil {
				defer func() { _ = entClient.Close() }()
			}
			_, err = hub.New(hub.ServerConfig{
				HubID:                   "chart-contract-hub",
				RequireStableSigningKey: tc.requireStable,
				SharedSigningSecret:     tc.sharedSecret,
				SecretBackend:           secret.NewLocalBackend(s, "chart-contract-hub", tc.sharedSecret),
			}, s)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("hub.New returned no error; the chart's claim that this shape cannot start is false")
				}
				if !strings.Contains(err.Error(), tc.wantErrContain) {
					t.Fatalf("hub.New refused for a different reason than the chart claims.\n got: %v\nwant substring: %q", err, tc.wantErrContain)
				}
				return
			}
			if err != nil {
				t.Fatalf("hub.New refused: %v", err)
			}
		})
		ran++
	}
	if ran != len(cases) {
		t.Fatalf("ran %d of %d cases", ran, len(cases))
	}
}

func validateRenderedChartSettingsYAML(t *testing.T, settingsYAML string) {
	t.Helper()

	// 1. Strict YAML decode into config.VersionedSettings with KnownFields(true).
	var vs config.VersionedSettings
	dec := yaml.NewDecoder(strings.NewReader(settingsYAML))
	dec.KnownFields(true)
	if err := dec.Decode(&vs); err != nil {
		t.Fatalf("strict KnownFields(true) decode into VersionedSettings failed: %v", err)
	}

	// 2. Real Hub startup validation: LoadGlobalConfig + validateRuntimeBrokerStartupSettings.
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("SCION_IMAGE_REGISTRY", "")
	gdir := filepath.Join(home, ".scion")
	if err := os.MkdirAll(gdir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gdir, "settings.yaml"), []byte(settingsYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := config.LoadGlobalConfig(gdir)
	if err != nil {
		t.Fatalf("LoadGlobalConfig failed: %v", err)
	}
	flatInstances, err := validateRuntimeBrokerStartupSettings(cfg, "", gdir)
	if err != nil {
		t.Fatalf("validateRuntimeBrokerStartupSettings failed: %v", err)
	}
	if len(flatInstances) != 1 {
		t.Fatalf("expected 1 flat Runtime Broker instance, got %d", len(flatInstances))
	}
	if flatInstances[0].RuntimeTarget == nil || flatInstances[0].RuntimeTarget.Type != "kubernetes" {
		t.Fatalf("expected kubernetes runtime target, got %+v", flatInstances[0].RuntimeTarget)
	}

	// 3. Direct ValidateNoUnconvertedHostedProfiles check + absence of retired top-level keys.
	if err := config.ValidateNoUnconvertedHostedProfiles(gdir); err != nil {
		t.Fatalf("ValidateNoUnconvertedHostedProfiles failed: %v", err)
	}
	var raw map[string]any
	if err := yaml.Unmarshal([]byte(settingsYAML), &raw); err != nil {
		t.Fatalf("raw YAML unmarshal failed: %v", err)
	}
	for _, retired := range []string{"active_profile", "profiles", "runtimes"} {
		if _, exists := raw[retired]; exists {
			t.Fatalf("rendered settings.yaml must not contain retired top-level key %q", retired)
		}
	}

	// 4. Broker image registry presence check.
	if err := requireImageRegistryForBrokerAt(""); err != nil {
		t.Fatalf("requireImageRegistryForBrokerAt failed: %v", err)
	}
}

// TestHelmChartRuntimeBrokerSettings validates every committed scion-hub golden
// and (when helm is on PATH) every live helm template render of ci/values-*.yaml
// against the Hub binary's real settings parser and startup Runtime Broker checks.
func TestHelmChartRuntimeBrokerSettings(t *testing.T) {
	goldens, err := filepath.Glob(filepath.Join(chartDir, "golden", "*.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(goldens)
	if len(goldens) != 6 {
		t.Fatalf("expected 6 golden files, found %d: %v", len(goldens), goldens)
	}

	withSettings := 0
	withoutSettings := 0
	for _, path := range goldens {
		name := filepath.Base(path)
		t.Run("golden/"+name, func(t *testing.T) {
			settingsYAML, err := settingsFromGolden(path)
			if err != nil {
				if name == "existing-secret.yaml" {
					withoutSettings++
					return
				}
				t.Fatalf("extract settings.yaml from %s: %v", name, err)
			}
			withSettings++
			validateRenderedChartSettingsYAML(t, settingsYAML)
		})
	}
	if withSettings != 5 || withoutSettings != 1 {
		t.Fatalf("golden settings coverage mismatch: withSettings=%d (want 5), withoutSettings=%d (want 1)", withSettings, withoutSettings)
	}

	// Positive controls (anti-vacuity): prove the validator rejects both legacy
	// hosted profile settings and unknown YAML keys.
	t.Run("positive_control/legacy_hosted_profiles_rejected", func(t *testing.T) {
		legacyYAML := `schema_version: "1"
active_profile: default
image_registry: us-docker.pkg.dev/example-project/example-repo
server:
  mode: hosted
  hub:
    hub_id: legacy-test
  broker:
    host: 127.0.0.1
    port: 9800
profiles:
  default:
    runtime: kubernetes
runtimes:
  kubernetes:
    type: kubernetes
    namespace: scion-system
    gke: true
`
		home := t.TempDir()
		t.Setenv("HOME", home)
		gdir := filepath.Join(home, ".scion")
		if err := os.MkdirAll(gdir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(gdir, "settings.yaml"), []byte(legacyYAML), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := config.LoadGlobalConfig(gdir)
		if err != nil {
			t.Fatalf("LoadGlobalConfig on legacy fixture: %v", err)
		}
		_, err = validateRuntimeBrokerStartupSettings(cfg, "", gdir)
		if err == nil || !strings.Contains(err.Error(), "unconverted hosted profile settings") {
			t.Fatalf("expected error containing %q, got %v", "unconverted hosted profile settings", err)
		}
	})

	t.Run("positive_control/unknown_top_level_key_rejected", func(t *testing.T) {
		unknownYAML := `schema_version: "1"
_unknown_ci_control_key: true
server:
  mode: hosted
`
		var vs config.VersionedSettings
		dec := yaml.NewDecoder(strings.NewReader(unknownYAML))
		dec.KnownFields(true)
		if err := dec.Decode(&vs); err == nil {
			t.Fatal("expected KnownFields(true) decode to reject unknown top-level key, got nil")
		}
	})

	t.Run("live_helm_template", func(t *testing.T) {
		helmBin, err := exec.LookPath("helm")
		if err != nil {
			t.Skip("helm not on PATH; skipping live helm template validation")
		}
		fixtures, err := filepath.Glob(filepath.Join(chartDir, "ci", "values-*.yaml"))
		if err != nil {
			t.Fatal(err)
		}
		sort.Strings(fixtures)
		if len(fixtures) == 0 {
			t.Fatal("no ci/values-*.yaml fixtures found")
		}
		validated := 0
		for _, fixture := range fixtures {
			base := filepath.Base(fixture)
			if base == "values-unknown-key.yaml" {
				continue
			}
			// Skip fixtures that use config.existingSecret (chart renders no settings.yaml).
			rawVals, err := os.ReadFile(fixture)
			if err != nil {
				t.Fatalf("read %s: %v", base, err)
			}
			var valsMap map[string]any
			if err := yaml.Unmarshal(rawVals, &valsMap); err != nil {
				t.Fatalf("parse %s: %v", base, err)
			}
			if cfgMap, ok := valsMap["config"].(map[string]any); ok {
				if es, ok := cfgMap["existingSecret"].(string); ok && strings.TrimSpace(es) != "" {
					continue
				}
			}
			t.Run(base, func(t *testing.T) {
				cmd := exec.Command(helmBin, "template", "ci-settings-check", chartDir, "-f", fixture, "--namespace", "ci-test")
				out, err := cmd.CombinedOutput()
				if err != nil {
					t.Fatalf("helm template failed for %s: %v\n%s", base, err, string(out))
				}
				settingsYAML, err := settingsFromRenderedYAML(string(out))
				if err != nil {
					t.Fatalf("extract settings.yaml from live render of %s: %v", base, err)
				}
				validateRenderedChartSettingsYAML(t, settingsYAML)
			})
			validated++
		}
		if validated == 0 {
			t.Fatal("live helm template subtest validated 0 fixtures")
		}
	})
}
