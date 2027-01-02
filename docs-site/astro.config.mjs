/**
 * Copyright 2026 Google LLC
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

// @ts-check
import { defineConfig } from 'astro/config';
import starlight from '@astrojs/starlight';
import d2 from 'astro-d2';
import starlightLinksValidator from 'starlight-links-validator';
import { getBuildVersionConfig } from './src/lib/versioning.mjs';
import { scionRewriteBaseIntegration } from './src/plugins/rewrite-scion-base.mjs';

const buildVersion = getBuildVersionConfig();

// The Hosted user journey is shared by both hosted tiers (Single-node and HA).
// The pages live once under `hosted/user/`; both tiers reference the same slugs
// so we link rather than duplicate.
const hostedUserGuide = {
	label: 'User Guide',
	items: [
		{ label: 'Connecting to a Hub', slug: 'hosted/user/hosted-user' },
		{ label: 'Working with Several Hubs', slug: 'hosted/user/multiple-hubs' },
		{ label: 'Windows', slug: 'hosted/user/windows' },
		{ label: 'User Access Tokens', slug: 'hosted/user/personal-access-tokens' },
		{ label: 'Linked Identities (Experimental)', slug: 'hosted/user/multi-identity' },
		{ label: 'Test Identities on Another Test Hub', slug: 'hosted/user/test-identity-target-hubs' },
		{ label: 'CLI from a Coding Agent', slug: 'hosted/user/coding-agent-cli' },
		{ label: 'Receiving Replies (Third-Party Agents)', slug: 'hosted/user/receiving-replies' },
		{ label: 'Secrets & Environment', slug: 'hosted/user/secrets' },
		{ label: 'Pre-Start Hooks', slug: 'hosted/user/pre-start-hooks' },
		{ label: 'Exporting and Importing Project Templates', slug: 'hosted/user/project-template-bundles' },
		{ label: 'Agent Plugins (Experimental)', slug: 'local/agent-plugins' },
		{ label: 'Port Forwarding & Auto-Expose', slug: 'hosted/user/port-forwarding' },
		{ label: 'MCP Client Auth (Experimental)', slug: 'hosted/user/mcp-client-auth' },
		{ label: 'Messaging & Notifications', slug: 'hosted/user/messaging' },
		{ label: 'Operational Quotas & Budgets (Experimental)', slug: 'hosted/user/operational-quotas' },
		{ label: 'Approved Commands', slug: 'hosted/user/approved-commands' },
		{ label: 'Using Artifacts', slug: 'hosted/user/artifacts' },
		{ label: 'HTML Artifact Reviews (Experimental)', slug: 'hosted/user/html-artifact-reviews' },
		{ label: 'Scheduling & Events', slug: 'hosted/user/scheduling' },
		{ label: 'Triggers & Webhooks', slug: 'hosted/user/triggers' },
		{ label: 'Route Chat Content to an Agent', slug: 'hosted/user/chat-content-routing' },
		{ label: 'Working with GitHub', slug: 'hosted/user/github' },
		{ label: 'GitHub Triggers Reference', slug: 'hosted/user/github-triggers' },
		{ label: 'Scheduled Chat Messages', slug: 'hosted/user/scheduled-send' },
		{ label: 'Voice Mode Hands-Free Turns (Experimental)', slug: 'hosted/user/voice-hands-free' },
		{ label: 'External Channels', slug: 'hosted/user/external-channels' },
		{ label: 'A2A Protocol Bridge', slug: 'hosted/user/a2a-bridge' },
		{ label: 'MCP Server (Experimental)', slug: 'hosted/user/mcp-server' },
		{ label: 'AWS Federation', slug: 'hosted/user/aws-federation' },
	],
};

const legacyRedirectTargets = {
	'/advanced-local/local-governance': '/local/local-governance/',
	'/advanced-local/agent-lifecycle': '/local/agent-lifecycle/',
	'/advanced-local/workspace': '/local/workspace/',
	'/advanced-local/templates': '/local/templates/',
	'/advanced-local/agent-credentials': '/local/agent-credentials/',
	'/advanced-local/custom-images': '/local/custom-images/',
	'/advanced-local/tmux': '/local/tmux/',
	'/advanced-local/completions': '/local/completions/',
	'/advanced-local/workstation-server': '/workstation/workstation-server/',
	'/workspaces-and-sharing': '/local/workspaces-and-sharing/',
	'/hub-user/dashboard': '/workstation/dashboard/',
	'/hub-user/git-projects': '/workstation/git-projects/',
	'/hub-user/hosted-user': '/hosted/user/hosted-user/',
	'/hub-user/personal-access-tokens': '/hosted/user/personal-access-tokens/',
	'/hub-user/secrets': '/hosted/user/secrets/',
	'/hub-user/messaging': '/hosted/user/messaging/',
	'/hub-user/external-channels': '/hosted/user/external-channels/',
	'/hub-user/runtime-broker': '/hosted/ha/runtime-broker/',
	'/hub-user/multi-broker': '/hosted/ha/multi-broker/',
	'/hub-admin/hub-server': '/hosted/single-node/hub-server/',
	'/hub-admin/hub-setup-gce': '/hosted/single-node/hub-setup-gce/',
	'/hub-admin/auth': '/hosted/single-node/auth/',
	'/hub-admin/observability': '/hosted/single-node/observability/',
	'/hub-admin/metrics': '/hosted/single-node/metrics/',
	'/hub-admin/kubernetes': '/hosted/ha/kubernetes/',
	'/hub-admin/auth-proxy-iap': '/hosted/ha/auth-proxy-iap/',
	'/hub-admin/permissions': '/hosted/ha/permissions/',
	'/hub-admin/lifecycle-hooks': '/hosted/ha/lifecycle-hooks/',
	'/development/logging': '/contributing/logging/',
};

// https://astro.build/config
export default defineConfig({
	site: 'https://googlecloudplatform.github.io',
	base: buildVersion.base,
	// Preserve old URLs after the mode-axis restructure so inbound links do not 404.
	redirects: Object.fromEntries(
		Object.entries(legacyRedirectTargets).map(([from, to]) => [from, `${buildVersion.base}${to}`]),
	),
	integrations: [
		scionRewriteBaseIntegration({ base: buildVersion.base }),
		d2(),
		starlight({
			plugins: [starlightLinksValidator()],
			title: 'Scion',
			components: {
				Banner: './src/components/Banner.astro',
				ThemeSelect: './src/components/ThemeSelect.astro',
			},
			social: [
				{ icon: 'github', label: 'GitHub', href: 'https://github.com/GoogleCloudPlatform/scion' },
			],
			sidebar: [
				{
					label: 'Introduction & Foundations',
					items: [
						{ label: 'Overview', slug: 'overview' },
						{ label: 'Choosing a Mode', slug: 'choosing-a-mode' },
						{ label: 'Core Concepts', slug: 'concepts' },
						{ label: 'Philosophy', slug: 'philosophy' },
						{ label: 'Supported Harnesses', slug: 'supported-harnesses' },
						{ label: 'Glossary', slug: 'glossary' },
						{
							label: 'Release Notes',
							items: [
								{ label: 'Overview', slug: 'release-notes' },
								{ label: 'v0.6.0-preview.3', slug: 'release-notes/v0-6-0-preview-3' },
								{ label: 'v0.6.0-preview.2', slug: 'release-notes/v0-6-0-preview-2' },
								{ label: 'v0.6.0-preview.1', slug: 'release-notes/v0-6-0-preview-1' },
								{ label: 'v0.5.0', slug: 'release-notes/v0-5-0' },
								{ label: 'v0.5.0-preview.3', slug: 'release-notes/v0-5-0-preview-3' },
								{ label: 'v0.5.0-preview.2', slug: 'release-notes/v0-5-0-preview-2' },
								{ label: 'v0.5.0-preview.1', slug: 'release-notes/v0-5-0-preview-1' },
								{ label: 'v0.4.0', slug: 'release-notes/v0-4-0' },
								{ label: 'v0.4.0-preview.6', slug: 'release-notes/v0-4-0-preview-6' },
								{ label: 'v0.4.0-preview.5', slug: 'release-notes/v0-4-0-preview-5' },
								{ label: 'v0.4.0-preview.4', slug: 'release-notes/v0-4-0-preview-4' },
								{ label: 'v0.4.0-preview.3', slug: 'release-notes/v0-4-0-preview-3' },
								{ label: 'v0.4.0-preview.2', slug: 'release-notes/v0-4-0-preview-2' },
								{ label: 'v0.4.0-preview.1', slug: 'release-notes/v0-4-0-preview-1' },
								{ label: 'v0.3.0', slug: 'release-notes/v0-3-0' },
								{ label: 'v0.3.0-preview.7', slug: 'release-notes/v0-3-0-preview-7' },
								{ label: 'v0.3.0-preview.6', slug: 'release-notes/v0-3-0-preview-6' },
								{ label: 'Oct 26 -- Nov 1', slug: 'release-notes/2026-10-26' },
								{ label: 'Oct 19 -- 25', slug: 'release-notes/2026-10-19' },
								{ label: 'Oct 12 -- 18', slug: 'release-notes/2026-10-12' },
								{ label: 'Oct 5 -- 11', slug: 'release-notes/2026-10-05' },
								{ label: 'Sep 28 -- Oct 4', slug: 'release-notes/2026-09-28' },
								{ label: 'Sep 21 -- 27', slug: 'release-notes/2026-09-21' },
								{ label: 'Sep 14 -- 20', slug: 'release-notes/2026-09-14' },
								{ label: 'Sep 7 -- 13', slug: 'release-notes/2026-09-07' },
								{ label: 'Aug 31 -- Sep 6', slug: 'release-notes/2026-08-31' },
								{ label: 'Aug 24 -- 30', slug: 'release-notes/2026-08-24' },
								{ label: 'Aug 17 -- 23', slug: 'release-notes/2026-08-17' },
								{ label: 'Aug 10 -- 16', slug: 'release-notes/2026-08-10' },
								{ label: 'Aug 3 -- 9', slug: 'release-notes/2026-08-03' },
								{ label: 'Jul 27 -- Aug 2', slug: 'release-notes/2026-07-27' },
								{ label: 'Jul 19 -- 25', slug: 'release-notes/2026-07-19' },
								{ label: 'Jul 12 -- 19', slug: 'release-notes/2026-07-12' },
								{ label: 'Archive (Daily)', slug: 'release-notes-archive' },
							],
						},
					],
				},
				{
					label: 'Getting Started (Workstation)',
					items: [
						{ label: 'Installation', slug: 'getting-started/install' },
						{ label: 'Onboarding Wizard', slug: 'getting-started/onboarding' },
						{ label: 'Tutorial', slug: 'getting-started/tutorial' },
						{ label: 'Setting Up Telegram', slug: 'getting-started/telegram' },
						{ label: 'Setting Up Discord', slug: 'getting-started/discord' },
					],
				},
				{
					label: 'Agents on Your Machine',
					items: [
						{ label: 'Local Configuration', slug: 'local/local-governance' },
						{ label: 'Working with Agents', slug: 'local/agent-lifecycle' },
						{ label: 'About Workspaces', slug: 'local/workspace' },
						{ label: 'Workspaces & Sharing Modes', slug: 'local/workspaces-and-sharing' },
						{ label: 'Templates & Roles', slug: 'local/templates' },
						{ label: 'Skills (Authoring & Publishing)', slug: 'local/skills' },
						{ label: 'Agent Plugins (Experimental)', slug: 'local/agent-plugins' },
						{ label: 'GCP Skill Registry', slug: 'local/skill-registry-gcp' },
						{ label: 'Agent Credentials', slug: 'local/agent-credentials' },
						{ label: 'Custom Images', slug: 'local/custom-images' },
						{ label: 'Tmux Sessions', slug: 'local/tmux' },
						{ label: 'Apple Container DNS', slug: 'local/apple-container' },
						{ label: 'Docker Sandboxes (Experimental)', slug: 'local/docker-sandbox' },
						{ label: 'CLI Updates & Hub Hosting', slug: 'local/cli-updates' },
						{ label: 'Shell Completions', slug: 'local/completions' },
					],
				},
				{
					label: 'Workstation Mode',
					items: [
						{ label: 'The Combo Server', slug: 'workstation/workstation-server' },
						{ label: 'The Web Dashboard', slug: 'workstation/dashboard' },
						{ label: 'Projects (Hub-managed vs Linked)', slug: 'workstation/git-projects' },
					],
				},
				{
					label: 'Hosted — Single-node',
					items: [
						hostedUserGuide,
						{
							label: 'Admin Guide',
							items: [
							        { label: 'Single-node Overview', slug: 'hosted/single-node/overview' },
							        { label: 'Hub Setup', slug: 'hosted/single-node/hub-server' },
							        { label: 'Deploy on a VM (GCE)', slug: 'hosted/single-node/hub-setup-gce' },
							        { label: 'Deploy on a VM (Hardened Org)', slug: 'hosted/single-node/hub-setup-gce-hardened-org' },
							        { label: 'Metadata Host Hardening', slug: 'hosted/single-node/metadata-host-hardening' },
							        { label: 'Deploy on Cloud Run (Sandbox)', slug: 'hosted/single-node/hub-setup-cloudrun' },
							        { label: 'Auth & Tenancy', slug: 'hosted/single-node/auth' },
							        { label: 'SCIM Provisioning', slug: 'hosted/single-node/scim' },
							        { label: 'Federated Workloads (Experimental)', slug: 'hosted/single-node/federated-workloads' },
							        { label: 'Appearance & Branding', slug: 'hosted/single-node/branding' },
							        { label: 'GitHub App Setup', slug: 'hosted/single-node/github-app' },
							        { label: 'Jira Cloud Setup', slug: 'hosted/single-node/jira' },
							        { label: 'Managed Agents', slug: 'hosted/single-node/managed-agents' },
								{ label: 'Skill Registry & Federation', slug: 'hosted/single-node/skill-registry' },
								{ label: 'Large File Uploads', slug: 'hosted/ha/large-uploads' },
								{ label: 'Trajectory Converter Job', slug: 'hosted/ha/trajectory-converter' },
								{ label: 'Observability', slug: 'hosted/single-node/observability' },
								{ label: 'Metrics', slug: 'hosted/single-node/metrics' },
								{ label: 'Hub Monitoring Dashboard', slug: 'hosted/single-node/hub-monitoring-dashboard' },
							],
						},
					],
				},
				{
					label: 'Hosted — HA',
					items: [
						hostedUserGuide,
						{
							label: 'Admin Guide',
							items: [
								{ label: 'HA Overview', slug: 'hosted/ha/overview' },
								{ label: 'Sizing for Long-Lived Connections', slug: 'hosted/ha/sizing' },
								{ label: 'Deploy on GCP (Cloud Run + GKE)', slug: 'hosted/ha/setup-gcp' },
								{ label: 'Multi-Hub HA with Terraform', slug: 'hosted/ha/terraform' },
								{ label: 'Deploy via Helm (GKE)', slug: 'hosted/ha/helm' },
								{ label: 'Kubernetes Runtime', slug: 'hosted/ha/kubernetes' },
								{ label: 'Metadata Host Hardening', slug: 'hosted/single-node/metadata-host-hardening' },
								{ label: 'Runtime Brokers & Profiles', slug: 'hosted/ha/runtime-broker' },
								{ label: 'Managed Agents', slug: 'hosted/single-node/managed-agents' },
								{ label: 'Skill Registry & Federation', slug: 'hosted/single-node/skill-registry' },
								{ label: 'Multi-Broker Setup', slug: 'hosted/ha/multi-broker' },
								{ label: 'S3-Compatible Object Storage', slug: 'hosted/ha/object-storage-s3' },
								{ label: 'Shared Project Storage', slug: 'hosted/ha/shared-project-storage' },
								{ label: 'Identity & Access (RBAC)', slug: 'hosted/ha/permissions' },
								{ label: 'SCIM Provisioning', slug: 'hosted/single-node/scim' },
								{ label: 'Federated Workloads (Experimental)', slug: 'hosted/single-node/federated-workloads' },
								{ label: 'Proxy Auth (IAP)', slug: 'hosted/ha/auth-proxy-iap' },
								{ label: 'Separate Conduit Relays', slug: 'hosted/ha/separate-relay' },
								{ label: 'Standalone MCP Server', slug: 'hosted/ha/mcp-standalone' },
								{ label: 'Lifecycle Hooks', slug: 'hosted/ha/lifecycle-hooks' },
								{ label: 'Large File Uploads', slug: 'hosted/ha/large-uploads' },
								{ label: 'Trajectory Converter Job', slug: 'hosted/ha/trajectory-converter' },
								{ label: 'Appearance & Branding', slug: 'hosted/single-node/branding' },
								{ label: 'Observability', slug: 'hosted/single-node/observability' },
								{ label: 'Metrics', slug: 'hosted/single-node/metrics' },
								{ label: 'Hub Monitoring Dashboard', slug: 'hosted/single-node/hub-monitoring-dashboard' },
							],
						},
					],
				},
				{
					label: 'Technical Reference',
					items: [{ autogenerate: { directory: 'reference' } }],
				},
				{
					label: 'Contributing',
					items: [{ autogenerate: { directory: 'contributing' } }],
				},
			],
		}),
	],
});
