package cloud

import (
	"fmt"
	"html/template"
	"time"
)

// Values from the export appear only as escaped text. Native disclosure
// controls keep long series browsable without scripts or external assets.
var historyTemplate = template.Must(template.New("history").Funcs(template.FuncMap{
	"utc": func(t int64) string {
		if t == 0 {
			return "—"
		}
		return time.Unix(t, 0).UTC().Format(time.DateTime)
	},
	"pct": func(v *float64) string {
		if v == nil {
			return "—"
		}
		return fmt.Sprintf("%.1f%%", *v)
	},
}).Parse(`<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta http-equiv="Content-Security-Policy" content="default-src 'none'; style-src 'unsafe-inline'; base-uri 'none'; form-action 'none'">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>AgentSmith Cloud · Offline history</title>
<style>
body{margin:0 auto;padding:2rem 4%;max-width:78rem;font:1rem/1.5 system-ui,sans-serif;color:#172c38;background:#f6f8fa}
header{border-top:4px solid #126854;padding-top:1rem}
h1,h2,h3,p{margin:.35rem 0;overflow-wrap:anywhere}
h2{margin-top:2rem}
header strong,summary{color:#126854;font-weight:650}
article,section{margin:1rem 0;padding:1rem;background:white;border:1px solid #d4dfe3;border-radius:.6rem}
summary{cursor:pointer;padding:.5rem 0}
div{overflow:auto;max-height:36rem}
table{width:100%;border-collapse:collapse;text-align:left;white-space:nowrap;font-variant-numeric:tabular-nums;font-size:.925rem}
th,td{padding:.5rem .75rem;border-bottom:1px solid #dce5e7}
th{position:sticky;top:0;background:#e8f1f2}
tr:nth-child(even){background:#f6f8fa}
@media print{div{overflow:visible;max-height:none}th{position:static}table{font-size:8pt;white-space:normal}}
</style>
</head>
<body>
<header><strong>AgentSmith Cloud · Offline history</strong>
<h1><bdi>{{.Workspace}}</bdi></h1>
<p>Exported {{utc .ExportedAt}} UTC · {{len .Devices}} devices · {{len .Repos}} repositories · {{len .Jobs}} jobs</p>
<p>This snapshot does not update. All times are UTC. A dash (—) means unavailable.</p>
</header>
<main>
<h2>Devices</h2>
{{range .Devices}}
<article>
<h3>{{.Alias}}</h3>
<p>{{.Mode}} · {{.OS}} / {{.Arch}} · {{if .Online}}Online{{else}}Offline{{end}} at export · Last seen {{utc .LastSeen}}</p>
<p>CPU {{pct .CPU}} · Memory {{pct .Memory}} · Disk {{pct .Disk}}{{if eq .Mode "ci"}} · Busy runners {{if .RunnerCount}}{{.BusyCount}} of {{.RunnerCount}}{{else}}—{{end}}{{end}}</p>
<p>Device ID <code>{{.ID}}</code></p>
{{if .Samples}}<details><summary>Metric samples ({{len .Samples}})</summary>
<div tabindex="0"><table><thead><tr><th>Observed</th><th>CPU</th><th>Memory</th><th>Disk</th></tr></thead>
<tbody>{{range .Samples}}<tr><td>{{utc .At}}</td><td>{{pct .CPU}}</td><td>{{pct .Memory}}</td><td>{{pct .Disk}}</td></tr>
{{end}}</tbody></table></div></details>{{else}}<p>No retained samples.</p>{{end}}
</article>
{{else}}<p>No devices in this export.</p>{{end}}
<h2>GitHub</h2>
<section>
<p>{{if .Connected}}Last sync {{utc .LastSync}}{{if .Stale}} · Data was stale at export{{end}}{{if .Problem}} ({{.Problem}}){{end}}{{else}}Disconnected at export{{end}}</p>
{{if .Repos}}<details><summary>Selected repositories ({{len .Repos}})</summary>
<ul>{{range .Repos}}<li>{{.Name}} · ID {{.ID}}</li>{{end}}</ul></details>{{end}}
<h3>Jobs</h3>
{{if .Jobs}}<p>Runner IDs identify registrations. The export omits device mappings.</p>
<div tabindex="0"><table><thead><tr><th>Repository</th><th>Job ID</th><th>Status</th><th>Conclusion</th><th>Queued</th><th>Started</th><th>Completed</th><th>Runner ID</th></tr></thead>
<tbody>{{range .Jobs}}<tr><td>{{.Repo}}</td><td>{{.ID}}</td><td>{{.Status}}</td><td>{{or .Conclusion "—"}}</td><td>{{utc .Queued}}</td><td>{{utc .Started}}</td><td>{{utc .Completed}}</td><td>{{or .RunnerID "—"}}</td></tr>
{{end}}</tbody></table></div>{{else}}<p>No jobs in this export.</p>{{end}}
</section>
</main>
</body></html>`))
