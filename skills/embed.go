// Package skills embeds the worklog skill, so the MCP workflow_rules prompt serves the same
// text the skill bundle installs (ADR 0005). tiers.go cuts the tier list from the embedded
// skill's tier table, for config and item_upsert (ADR 0011).
package skills

import "embed"

//go:embed worklog/SKILL.md worklog/template.md
var Worklog embed.FS
