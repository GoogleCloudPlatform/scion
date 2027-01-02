// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package cmd

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/brokercredentials"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/transportauth"
	"github.com/GoogleCloudPlatform/scion/pkg/transportauth/adcsource"
	"github.com/GoogleCloudPlatform/scion/pkg/util/privatefs"
	"github.com/GoogleCloudPlatform/scion/pkg/version"
	"github.com/spf13/cobra"
)

const (
	// envBrokerJoinToken holds the join token for 'runtime-broker join'.
	envBrokerJoinToken = "SCION_BROKER_JOIN_TOKEN"
	// envBrokerID holds the broker ID for 'runtime-broker join'.
	envBrokerID = "SCION_BROKER_ID"
	// brokerJoinTokenPrefix matches hub.JoinTokenPrefix; the cmd package
	// does not import the hub server package for one constant.
	brokerJoinTokenPrefix = "scion_join_"
)

var (
	brokerJoinBrokerID  string
	brokerJoinTokenFile string
	brokerJoinForce     bool
)

var brokerJoinCmd = &cobra.Command{
	Use:   "join",
	Short: "Join this host to the Hub with a join token",
	Long: `Join this host to the Hub as an existing broker, using a join token.

A user with access to the Hub creates the broker and a join token on their own
machine with 'scion hub brokers join-token create <broker-name>'. This command
then runs on the broker host. It needs no Hub user credential: the join token
is the only credential it sends.

The join token is read from the file named by --token-file ('-' reads it from
stdin), or else from the SCION_BROKER_JOIN_TOKEN environment variable. There is
no command-line flag that takes the token itself.

The command refuses to run if this host already has credentials for the hub
connection, or if its settings already name a different broker ID, unless
--force is given. With --force those credentials and settings are replaced.

The Hub is resolved as for every hub command: --hub, SCION_HUB_ENDPOINT, the
hub of a linked project directory, or the current hub ('scion use --hub <name>').

This command will:
1. Check whether the local broker server is running (a warning only, so the
   host can join before 'scion runtime-broker start')
2. Exchange the join token for broker credentials
3. Save the credentials and the broker ID for future authentication

It does not add the broker to any project. Use 'scion runtime-broker provide'
for that.

Examples:
  # Token in the environment
  SCION_HUB_ENDPOINT=https://hub.example.com \
  SCION_BROKER_JOIN_TOKEN=<token> \
  scion runtime-broker join --broker-id <broker-id>

  # Token in a file, or on stdin
  scion runtime-broker join --broker-id <broker-id> --token-file /run/secrets/scion-join
  get-secret scion-join | scion runtime-broker join --broker-id <broker-id> --token-file -`,
	RunE: runBrokerJoin,
}

func init() {
	brokerCmd.AddCommand(brokerJoinCmd)

	brokerJoinCmd.Flags().StringVar(&brokerJoinBrokerID, "broker-id", "", "ID of the broker to join as (default: SCION_BROKER_ID)")
	brokerJoinCmd.Flags().StringVar(&brokerHubName, "name", "", "Name for this hub connection (derived from endpoint if not specified)")
	brokerJoinCmd.Flags().StringVar(&brokerTransportMode, "transport-mode", "", "Transport auth mode: 'iap' or 'cloudrun_invoker' (overrides SCION_TRANSPORT_MODE)")
	brokerJoinCmd.Flags().StringVar(&brokerTransportAudience, "transport-audience", "", "Transport auth OIDC audience (overrides SCION_TRANSPORT_AUDIENCE)")
	brokerJoinCmd.Flags().StringVar(&brokerTransportSA, "transport-sa", "", "Service account email for IAM Credentials transport auth (overrides SCION_TRANSPORT_SA)")
	brokerJoinCmd.Flags().StringVar(&brokerTransportIAPMethod, "transport-iap-method", "", "IAP token method: 'signjwt' or 'idtoken' (overrides SCION_TRANSPORT_IAP_METHOD)")
	brokerJoinCmd.Flags().IntVar(&brokerPort, "port", 0, brokerPortFlagUsage)
	brokerJoinCmd.Flags().StringVar(&brokerJoinTokenFile, "token-file", "", "Read the join token from this file ('-' for stdin) instead of SCION_BROKER_JOIN_TOKEN")
	brokerJoinCmd.Flags().BoolVar(&brokerJoinForce, "force", false, "Replace existing credentials for this hub connection and a different broker ID in settings")
}

// resolveBrokerJoinToken returns the join token, trimmed of surrounding
// whitespace. It is read from tokenFile when set ('-' reads stdin), and
// otherwise from SCION_BROKER_JOIN_TOKEN. A value without the scion_join_
// prefix is rejected here, before any request is sent. A token file that
// is not private (privatefs.CheckPrivate) is used, with a warning written
// to stderr.
func resolveBrokerJoinToken(tokenFile string, stdin io.Reader, stderr io.Writer) (string, error) {
	var token, source string
	switch tokenFile {
	case "":
		source = envBrokerJoinToken
		token = os.Getenv(envBrokerJoinToken)
		if strings.TrimSpace(token) == "" {
			return "", fmt.Errorf("no join token: set %s or pass --token-file", envBrokerJoinToken)
		}
	case "-":
		source = "stdin"
		data, err := readBrokerJoinTokenInput(stdin)
		if err != nil {
			return "", fmt.Errorf("failed to read the join token from stdin: %w", err)
		}
		token = data
	default:
		source = tokenFile
		f, err := os.Open(tokenFile)
		if err != nil {
			return "", fmt.Errorf("failed to read the join token file: %w", err)
		}
		// Checked on the open handle by privatefs: the
		// mode bits and owner on unix, the real DACL and owner on Windows
		// (where the command is gated; this keeps the warning honest if it
		// is ever reached).
		if perr := privatefs.CheckPrivate(f); perr != nil {
			_, _ = fmt.Fprintf(stderr, "Warning: %s has group or other permissions or another owner (%v); consider restricting it to %s\n", tokenFile, perr, privatefs.Describe(privatefs.Private))
		}
		data, err := readBrokerJoinTokenInput(f)
		_ = f.Close()
		if err != nil {
			return "", fmt.Errorf("failed to read the join token file %s: %w", tokenFile, err)
		}
		token = data
	}
	token = strings.TrimSpace(token)
	if token == "" {
		return "", fmt.Errorf("no join token in %s", source)
	}
	if !strings.HasPrefix(token, brokerJoinTokenPrefix) {
		return "", fmt.Errorf("the value in %s is not a join token (expected the %s prefix)", source, brokerJoinTokenPrefix)
	}
	return token, nil
}

// maxBrokerJoinTokenInput is the most --token-file reads from a file or
// stdin. A join token is well under 100 bytes.
const maxBrokerJoinTokenInput = 64 * 1024

// readBrokerJoinTokenInput reads all of r, failing if it holds more than
// maxBrokerJoinTokenInput bytes.
func readBrokerJoinTokenInput(r io.Reader) (string, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxBrokerJoinTokenInput+1))
	if err != nil {
		return "", err
	}
	if len(data) > maxBrokerJoinTokenInput {
		return "", fmt.Errorf("input is larger than %d bytes, which is too large for a join token", maxBrokerJoinTokenInput)
	}
	return string(data), nil
}

// checkBrokerJoinTarget refuses a join that would replace this host's
// existing broker identity: saved credentials for the hub connection, or a
// different broker ID in global settings. force skips both checks.
func checkBrokerJoinTarget(credStore *brokercredentials.MultiStore, globalDir, hubName, brokerID string, force bool) error {
	if force {
		return nil
	}
	if creds, err := credStore.Load(hubName); err == nil && creds != nil && creds.BrokerID != "" {
		return fmt.Errorf("this host already has credentials for hub connection '%s' (broker %s); pass --force to replace them", hubName, creds.BrokerID)
	}
	if gs, err := config.LoadSettings(globalDir); err == nil && gs.Hub != nil && gs.Hub.BrokerID != "" && gs.Hub.BrokerID != brokerID {
		return fmt.Errorf("this host's settings already name broker %s; pass --force to join as %s instead", gs.Hub.BrokerID, brokerID)
	}
	return nil
}

// resolveBrokerJoinBrokerID returns the broker ID from --broker-id, else
// SCION_BROKER_ID.
func resolveBrokerJoinBrokerID() (string, error) {
	id := strings.TrimSpace(brokerJoinBrokerID)
	if id == "" {
		id = strings.TrimSpace(os.Getenv(envBrokerID))
	}
	if id == "" {
		return "", fmt.Errorf("broker ID is required: pass --broker-id or set %s", envBrokerID)
	}
	return id, nil
}

// resolveBrokerTransportConfig merges broker transport CLI flags over
// SCION_TRANSPORT_* environment variables for join/register flows.
func resolveBrokerTransportConfig(flagMode, flagAudience, flagSA, flagIAPMethod, endpoint string) transportauth.BrokerTransportConfig {
	mode := strings.TrimSpace(flagMode)
	if mode == "" {
		mode = strings.TrimSpace(os.Getenv(transportauth.EnvTransportMode))
	}
	audience := strings.TrimSpace(flagAudience)
	if audience == "" {
		audience = strings.TrimSpace(os.Getenv(transportauth.EnvTransportAudience))
	}
	sa := strings.TrimSpace(flagSA)
	if sa == "" {
		sa = strings.TrimSpace(os.Getenv(transportauth.EnvTransportSA))
	}
	iapMethod := strings.TrimSpace(flagIAPMethod)
	if iapMethod == "" {
		iapMethod = strings.TrimSpace(os.Getenv(transportauth.EnvTransportIAPMethod))
	}
	return transportauth.BrokerTransportConfig{
		Mode:           mode,
		Audience:       audience,
		ServiceAccount: sa,
		IAPMethod:      iapMethod,
		HubEndpoint:    endpoint,
	}
}

// newUnauthenticatedHubClient returns a hub client that sends no user or
// broker credential. Transport auth (IAP / Cloud Run invoker) is still
// applied when configured, from the given flags (overriding SCION_TRANSPORT_*
// environment variables).
func newUnauthenticatedHubClient(endpoint, transportMode, transportAudience, transportSA, transportIAPMethod string) (hubclient.Client, error) {
	opts := []hubclient.Option{hubclient.WithTimeout(30 * time.Second)}
	cfg := resolveBrokerTransportConfig(transportMode, transportAudience, transportSA, transportIAPMethod, endpoint)
	src, mode, err := transportauth.ResolveBrokerTransportExplicit(cfg, adcsource.New)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve transport auth: %w", err)
	}
	if src != nil {
		opts = append(opts, hubclient.WithTransportAuth(src, mode))
	}
	return hubclient.New(endpoint, opts...)
}

func runBrokerJoin(cmd *cobra.Command, args []string) error {
	brokerID, err := resolveBrokerJoinBrokerID()
	if err != nil {
		return err
	}
	token, err := resolveBrokerJoinToken(brokerJoinTokenFile, cmd.InOrStdin(), cmd.ErrOrStderr())
	if err != nil {
		return err
	}

	globalDir, err := config.GetGlobalDir()
	if err != nil {
		return fmt.Errorf("failed to get global directory: %w", err)
	}
	// Load the broker's own global settings so the advertised profiles and
	// default profile do not depend on any project .scion discovered from
	// the working directory (ptone/scion#7311).
	settings, err := config.LoadSettings(globalDir)
	if err != nil {
		return fmt.Errorf("failed to load global settings: %w", err)
	}

	endpoint := invocationHubEndpoint()
	if endpoint == "" {
		return errHubNotConfigured
	}
	if err := checkBrokerHubURL(endpoint); err != nil {
		return err
	}

	// The broker server does not have to be running yet: a provisioning
	// script may join first and start the broker afterwards.
	port := resolveBrokerPort(cmd)
	if health, err := checkLocalBrokerServer(port); err != nil {
		fmt.Fprintf(os.Stderr, "Warning: broker server not running on port %d; start it with 'scion runtime-broker start' after joining\n", port)
	} else {
		fmt.Fprintf(os.Stderr, "Broker server is running (status: %s, version: %s)\n", health.Status, health.Version)
	}

	hubName := brokerHubName
	if hubName == "" {
		hubName = brokercredentials.DeriveHubName(endpoint)
	}
	if hubName == "" {
		hubName = "default"
	}

	multiStore, migrated, migrationErr := initializeBrokerCredentialStore()
	if migrationErr != nil {
		fmt.Fprintf(os.Stderr, "Warning: failed to migrate legacy credentials: %v\n", migrationErr)
	} else if migrated {
		fmt.Fprintf(os.Stderr, "Migrated legacy credentials to %s\n", multiStore.Dir())
	}

	if err := checkBrokerJoinTarget(multiStore, globalDir, hubName, brokerID, brokerJoinForce); err != nil {
		return err
	}

	client, err := newUnauthenticatedHubClient(endpoint, brokerTransportMode, brokerTransportAudience, brokerTransportSA, brokerTransportIAPMethod)
	if err != nil {
		return err
	}

	// The configured broker name (see 'register --broker-name'), else
	// the hostname.
	hostname := config.LocalBrokerName("local-host")

	ctx, cancel := context.WithTimeout(cmd.Context(), 60*time.Second)
	defer cancel()

	joined, err := completeJoinAndPersist(ctx, client, brokerJoinParams{
		Settings:           settings,
		Endpoint:           endpoint,
		HubName:            hubName,
		BrokerID:           brokerID,
		JoinToken:          token,
		Hostname:           hostname,
		TransportMode:      brokerTransportMode,
		TransportAudience:  brokerTransportAudience,
		TransportSA:        brokerTransportSA,
		TransportIAPMethod: brokerTransportIAPMethod,
		CredStore:          multiStore,
	})
	if err != nil {
		return err
	}
	if joined.SaveErr != nil {
		// The hub has already issued the credentials; without the saved
		// copy this host cannot authenticate, so this is a failure.
		return fmt.Errorf("broker %s joined the hub, but saving its credentials failed: %w", joined.BrokerID, joined.SaveErr)
	}

	persistBrokerHubSettings(os.Stderr, globalDir, endpoint, joined.BrokerID)

	fmt.Printf("Broker %s joined hub %s; credentials saved to %s\n", joined.BrokerID, config.RedactURL(endpoint), multiStore.Dir())
	return nil
}

// brokerJoinParams are the inputs to completeJoinAndPersist.
type brokerJoinParams struct {
	// Settings supply the broker profiles and default profile sent to the hub.
	Settings *config.Settings
	// Endpoint is the hub endpoint recorded in the saved credentials.
	Endpoint string
	// HubName is the hub connection name the credentials are saved under.
	HubName   string
	BrokerID  string
	JoinToken string
	Hostname  string
	// TransportMode, TransportAudience, TransportSA, and TransportIAPMethod
	// come from flags; when empty, the SCION_TRANSPORT_* env values are
	// recorded.
	TransportMode      string
	TransportAudience  string
	TransportSA        string
	TransportIAPMethod string
	CredStore          *brokercredentials.MultiStore
}

// brokerJoinResult is the outcome of completeJoinAndPersist.
type brokerJoinResult struct {
	// BrokerID is the broker ID returned by the hub.
	BrokerID string
	// SaveErr is set when the join succeeded but the credentials could not
	// be saved. Callers decide whether that is fatal.
	SaveErr error
}

// completeJoinAndPersist redeems a join token at POST /api/v1/brokers/join
// and saves the returned HMAC credentials under p.HubName. It is shared by
// 'runtime-broker register' (which mints and redeems in one process) and
// 'runtime-broker join' (which redeems a token minted elsewhere).
func completeJoinAndPersist(ctx context.Context, client hubclient.Client, p brokerJoinParams) (*brokerJoinResult, error) {
	joinReq := &hubclient.JoinBrokerRequest{
		BrokerID:         p.BrokerID,
		JoinToken:        p.JoinToken,
		Hostname:         p.Hostname,
		Version:          version.Short(),
		HostOS:           runtime.GOOS,
		Capabilities:     brokerRegistrationCapabilities(),
		WorkspaceStorage: loadBrokerRegistrationWorkspaceStorage(),
	}

	joinResp, err := client.RuntimeBrokers().Join(ctx, joinReq)
	if err != nil {
		return nil, fmt.Errorf("failed to complete broker join: %w", err)
	}
	// The broker ID names the broker's state directory; refuse one that is
	// not a single path element before saving anything.
	if err := brokercredentials.ValidateBrokerIDPathElement(joinResp.BrokerID); err != nil {
		return nil, fmt.Errorf("failed to complete broker join: %w", err)
	}

	// Resolve transport config from flags, then env
	transportCfg := resolveBrokerTransportConfig(
		p.TransportMode,
		p.TransportAudience,
		p.TransportSA,
		p.TransportIAPMethod,
		p.Endpoint,
	)

	newCreds := &brokercredentials.BrokerCredentials{
		Name:               p.HubName,
		BrokerID:           joinResp.BrokerID,
		SecretKey:          joinResp.SecretKey,
		HubEndpoint:        p.Endpoint,
		AuthMode:           brokercredentials.AuthModeHMAC,
		RegisteredAt:       time.Now(),
		TransportMode:      transportCfg.Mode,
		TransportAudience:  transportCfg.Audience,
		TransportSA:        transportCfg.ServiceAccount,
		TransportIAPMethod: transportCfg.IAPMethod,
	}
	return &brokerJoinResult{
		BrokerID: joinResp.BrokerID,
		SaveErr:  p.CredStore.Save(newCreds),
	}, nil
}

// persistBrokerHubSettings records the broker ID and the broker's reporting
// hub in global settings. The hub goes to the server-scoped
// server.broker.hub_endpoint, and only when that is unset, so the first
// registration names the hub the broker reports to and later ones (extra
// hubs, kept in the broker credential store) do not move it. Hub
// connections live in the broker credential store (ptone/scion#3493). The
// hub endpoint is not written on a host that runs a co-located workstation
// hub (one with a dev token): there the key would take precedence over the
// co-located localhost and move the local broker onto the registered hub.
// The CLI's hub.endpoint is never written. Failures are reported to w as
// warnings, as 'register' has always done. A broker ID that is not a single
// path element is not saved, and neither is anything else (warned to w).
func persistBrokerHubSettings(w io.Writer, globalDir, endpoint, brokerID string) {
	if err := brokercredentials.ValidateBrokerIDPathElement(brokerID); err != nil {
		_, _ = fmt.Fprintf(w, "Warning: not saving the broker ID or hub settings: %v\n", err)
		return
	}
	// hub.brokerId first: on a legacy-format file this write migrates it to
	// the v1 format the in-place edit below needs.
	if err := config.UpdateSetting(globalDir, "hub.brokerId", brokerID, true); err != nil {
		_, _ = fmt.Fprintf(w, "Warning: failed to save broker ID: %v\n", err)
	}
	if endpoint != "" && apiclient.ResolveDevToken() != "" {
		slog.Debug("Not saving server.broker.hub_endpoint: this host runs a co-located workstation hub", "endpoint", config.RedactURL(endpoint))
	} else if endpoint != "" {
		if err := saveBrokerHubEndpointIfUnset(globalDir, endpoint); err != nil {
			_, _ = fmt.Fprintf(w, "Warning: failed to save hub endpoint to global settings: %v\n", err)
		}
	}
}

// checkBrokerHubURL applies the hub list's rule (config.ValidateHubURL)
// and the hub-broker transport rule (config.CheckHubTransport) to the hub
// URL of a broker registration, before anything is sent or saved. The
// registration sends the join token and receives the broker's HMAC secret,
// so it is refused for a hub that would be reached unencrypted over the
// network.
func checkBrokerHubURL(endpoint string) error {
	if err := config.ValidateHubURL(endpoint); err != nil {
		return fmt.Errorf("%w; pass a plain http(s) hub URL (no user info, query or fragment)", err)
	}
	if err := config.CheckHubTransport(endpoint); err != nil {
		return fmt.Errorf("refusing to register the broker with this hub: %w", err)
	}
	return nil
}

// brokerHubEndpointSettingPath is server.broker.hub_endpoint, the hub a
// standalone broker reports to.
var brokerHubEndpointSettingPath = []string{"server", "broker", "hub_endpoint"}

// saveBrokerHubEndpointIfUnset sets server.broker.hub_endpoint to endpoint
// in the settings file in dir, editing it in place, unless the file already
// sets it.
func saveBrokerHubEndpointIfUnset(dir, endpoint string) error {
	lock, err := config.LockSettingsDir(dir)
	if err != nil {
		return err
	}
	defer lock.Unlock()

	if vs, err := config.LoadSingleFileVersioned(dir); err == nil &&
		vs.Server != nil && vs.Server.Broker != nil && vs.Server.Broker.HubEndpoint != "" {
		return nil
	}
	staged, err := config.PrepareSettingsPathEdits(dir, []config.SettingsPathEdit{{Path: brokerHubEndpointSettingPath, Value: endpoint}})
	if err != nil {
		return err
	}
	return staged.Commit(lock)
}
