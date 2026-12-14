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

/**
 * Broker routes (broker UI Option A).
 *
 * The router (`main.ts` resolveRoute) delegates the two broker paths here.
 */

/** Same shape as the router's route entries. */
export interface BrokerRouteConfig {
  pattern: RegExp;
  tag: string;
  load: () => Promise<unknown>;
}

/** `/brokers` */
export const BROKERS_LIST_ROUTE = /^\/brokers$/;

/** `/brokers/{id}` */
export const BROKER_DETAIL_ROUTE = /^\/brokers\/[^/]+$/;

/** The Brokers area pages. */
export const AREA_BROKER_ROUTES: readonly BrokerRouteConfig[] = [
  {
    pattern: BROKERS_LIST_ROUTE,
    tag: 'scion-page-brokers-area',
    load: () => import('../components/pages/brokers-area.js'),
  },
  {
    pattern: BROKER_DETAIL_ROUTE,
    tag: 'scion-page-broker-area-detail',
    load: () => import('../components/pages/broker-area-detail.js'),
  },
];

/**
 * The route for a broker path, or null when `path` is not a broker path.
 */
export function resolveBrokerRoute(path: string): BrokerRouteConfig | null {
  return AREA_BROKER_ROUTES.find((r) => r.pattern.test(path)) ?? null;
}
