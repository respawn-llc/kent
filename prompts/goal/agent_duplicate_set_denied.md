Overwriting an existing goal is not allowed.
{{if eq .Status "paused"}}The current goal is paused. Wait for the user to resume it before doing further work on it.
{{else}}Continue working on the current goal. Once it is fully complete, run `{{.LaunchCommand}} goal complete`.
{{end}}Current goal:
<goal>
{{.Objective}}
</goal>
