/* ADAPT: Author-supplied dataset and domain labels for the Operations Dashboard starter.
 * Swapping this file (alongside index.html and scion-review.json) adapts the
 * dashboard to a new subject without editing dashboard.js or any CSS kit file.
 * Keep each item.id aligned with data-entity="..." and data-filter-entity="..." in index.html.
 */
window.DASHBOARD_CONFIG = {
  entitySingular: "region",
  entityPlural: "regions",
  allEntitiesLabel: "All regions",
  allStatusesLabel: "All statuses",
  primaryLabel: "units",
  targetLabel: "target",
  latencyUnit: "days",
  mutedStatusKey: "in-progress",
  primaryChartMax: 160,
  primaryChartTicks: [0, 40, 80, 120, 160],
  quarterlyLabels: ["Q1", "Q2", "Q3", "Q4"],
  statusLabels: {
    "on-schedule": "On schedule",
    "in-progress": "In progress"
  },
  items: [
    {
      id: "north",
      name: "North",
      primary: 140,
      target: 130,
      secondary: 3,
      latency: 2.1,
      rate: 99,
      statusKey: "on-schedule",
      statusLabel: "On schedule",
      quarterly: [31, 34, 36, 39]
    },
    {
      id: "east",
      name: "East",
      primary: 115,
      target: 115,
      secondary: 3,
      latency: 2.4,
      rate: 98,
      statusKey: "on-schedule",
      statusLabel: "On schedule",
      quarterly: [26, 28, 30, 31]
    },
    {
      id: "south",
      name: "South",
      primary: 98,
      target: 110,
      secondary: 3,
      latency: 2.9,
      rate: 96,
      statusKey: "in-progress",
      statusLabel: "In progress",
      quarterly: [22, 24, 25, 27]
    },
    {
      id: "west",
      name: "West",
      primary: 126,
      target: 120,
      secondary: 3,
      latency: 2.2,
      rate: 99,
      statusKey: "on-schedule",
      statusLabel: "On schedule",
      quarterly: [28, 30, 33, 35]
    }
  ]
};
