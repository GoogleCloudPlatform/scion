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

// Package substrateenv is the single source of truth for environment variable
// names (including egress trust bundle vars for V1SubstrateConfig.EgressTrustBundle
// and EgressTrustBundles, plus bootstrap auth verification vars) and fixed
// system-info mount paths shared between the Substrate broker runtime
// (pkg/runtime) and the in-actor control server (pkg/sciontool/substrate and
// cmd/sciontool/commands).
//
// Three independent consumers must never drift apart:
//   - pkg/runtime's buildActorTemplate sets the egress trust bundle vars (to
//     the bundle file, except SSL_CERT_DIR which gets the bundle's mount
//     directory) and bootstrap auth verification vars on the actor's container
//     Env, and mounts the system-info volume at SystemInfoMountPath;
//   - pkg/sciontool/substrate and cmd/sciontool/commands consume those exact
//     names and paths when verifying /scion/v1/bootstrap and when building
//     clean environments for /scion/v1/exec (see trustBundleEnvPairs);
//   - pkg/sciontool/initenv's StartupChildEnv forwards the trust bundle set
//     from PID 1 to startup child processes (such as git during workspace
//     setup).
//
// This package has no dependencies beyond the standard library (none at all,
// in fact), so both pkg/runtime (broker-side, heavy k8s/grpc dependencies)
// and pkg/sciontool/substrate (the agent-side sciontool binary, which must
// never import pkg/config — see execuser.go's own doc comment) can import
// it without pulling in the other's dependencies or creating an import
// cycle.
package substrateenv

const (
	// SystemInfoMountPath is the fixed read-only mount path for the Substrate
	// system-info volume inside the actor container.
	SystemInfoMountPath = "/run/ate"

	// ActorMetadataDirName is the volume-relative directory where atelet
	// projects per-actor identity fields (ActorMetadataDataSource).
	ActorMetadataDirName = "actor"

	// ActorMetadataAtespaceRelPath, ActorMetadataNameRelPath, and
	// ActorMetadataUIDRelPath are the volume-relative paths configured in
	// ActorMetadataDataSource for the actor's atespace, name, and UID.
	ActorMetadataAtespaceRelPath = ActorMetadataDirName + "/atespace"
	ActorMetadataNameRelPath     = ActorMetadataDirName + "/name"
	ActorMetadataUIDRelPath      = ActorMetadataDirName + "/uid"

	// ActorMetadataDir is the full absolute path to the read-only directory
	// holding atelet-projected actor identity files (atespace, name, uid).
	ActorMetadataDir = SystemInfoMountPath + "/" + ActorMetadataDirName

	// BootstrapJWTAudienceDefault is the fixed JWT audience bound to
	// MintActorJwt tokens minted for POST /scion/v1/bootstrap. Dedicated to
	// bootstrap so an actor JWT minted for outbound egress (or cloud STS)
	// cannot be replayed against /scion/v1/bootstrap.
	BootstrapJWTAudienceDefault = "scion-substrate-bootstrap"

	// EnvBootstrapJWTIssuer carries the trusted OIDC issuer URL for Substrate
	// actor JWTs (e.g. "https://idp.ate-system.svc") on the ActorTemplate
	// container. Public cluster configuration, never secret or per-agent.
	EnvBootstrapJWTIssuer = "SCION_SUBSTRATE_BOOTSTRAP_JWT_ISSUER"

	// EnvBootstrapJWTAudience carries the expected JWT audience for
	// POST /scion/v1/bootstrap on the ActorTemplate container.
	EnvBootstrapJWTAudience = "SCION_SUBSTRATE_BOOTSTRAP_JWT_AUDIENCE"

	// EnvBootstrapJWTJWKS carries the canonical public JSON Web Key Set
	// fetched from Substrate's OIDC issuer on the ActorTemplate container.
	// Public verification keys only, never secret or per-agent.
	EnvBootstrapJWTJWKS = "SCION_SUBSTRATE_BOOTSTRAP_JWT_JWKS"

	// EnvBootstrapAllowFirstWins is an explicit opt-in escape hatch set on
	// the ActorTemplate container only when the broker is configured with
	// bootstrap_auth: first_bootstrap_wins.
	EnvBootstrapAllowFirstWins = "SCION_SUBSTRATE_BOOTSTRAP_ALLOW_FIRST_WINS"
)

// BootstrapAuthEnvVarNames lists every bootstrap-authentication env var
// owned by the Substrate runtime and substrate-serve. Both buildBootstrapEnv
// (broker side) and handleBootstrap (serve side) drop/refuse these keys from
// per-agent bootstrap payloads, and runSubstrateServe unsets them after
// initializing the verifier so workload children do not inherit them.
var BootstrapAuthEnvVarNames = []string{
	EnvBootstrapJWTIssuer,
	EnvBootstrapJWTAudience,
	EnvBootstrapJWTJWKS,
	EnvBootstrapAllowFirstWins,
}

// TrustBundleVarNames lists every env var name buildActorTemplate points at
// the projected egress-gateway trust bundle, in the fixed order
// buildActorTemplate emits them (and trustBundleEnvPairs, when built,
// preserves). Every name's value is the bundle file itself
// (substrateTrustBundleFile in pkg/runtime) except SSL_CERT_DIR, whose
// value is the bundle's mount directory (SystemInfoMountPath) —
// both consumers already know this from their own context, so this
// package owns only the names, which is the only part that has to be
// shared.
var TrustBundleVarNames = []string{
	"NODE_EXTRA_CA_CERTS",
	"GIT_SSL_CAINFO",
	"SSL_CERT_FILE",
	"CURL_CA_BUNDLE",
	"REQUESTS_CA_BUNDLE",
	"DENO_CERT",
	"SSL_CERT_DIR",
}
