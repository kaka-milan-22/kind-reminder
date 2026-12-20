package tmpl

import "testing"

func TestCheckReferencesUsesTemplateTree(t *testing.T) {
	for _, tc := range []struct {
		source string
		valid  bool
	}{
		{`{{(index .steps "job-step").ExitCode}}`, true},
		{`{{if .job.Enabled}}{{.steps.a.Stdout}}{{end}}`, true},
		{`{{with .steps.a}}{{.Status}}{{end}}`, true},
		{`{{range .steps}}{{.Status}} {{$.job.Title}}{{end}}`, true},
		{`{{$key := "a"}}{{index .steps $key}}`, true},
		{`{{if false}}{{(index .steps "future").ExitCode}}{{end}}`, false},
		{`{{if false}}{{$.steps.missing.Status}}{{end}}`, false},
		{`{{.steps.a.Credentials}}`, false},
		{`{{.job.NotAField}}`, false},
		{`{{template "missing" .}}`, false},
		{`{{.unknown}}`, false},
		{`{{(index .steps ("future")).Status}}`, false},
		{`{{"future" | index .steps}}`, false},
		{`{{"a" | index .steps}}`, true},
		{`{{.job.Title | index .steps}}`, true},
		{`{{(.steps).a.Status}}`, true},
		{`{{(.steps).future.Status}}`, false},
		{`{{with .steps}}{{.a.Status}}{{end}}`, true},
		{`{{with .steps}}{{.future.Status}}{{end}}`, false},
		{`{{with .steps.a}}{{.Invalid}}{{end}}`, false},
		{`{{with .steps}}{{with .a}}{{.ExitCode}}{{end}}{{else}}{{.job.Title}}{{end}}`, true},
		{`{{with .steps}}{{(index . "future").ExitCode}}{{end}}`, false},
		{`{{with (index .steps "a")}}{{.Invalid}}{{end}}`, false},
		{`{{range .steps}}{{.Invalid}}{{end}}`, false},
		{`{{range $id, $result := .steps}}{{$result.Status}}{{end}}`, true},
		{`{{$s := .steps}}{{$s.future.Status}}`, false},
		{`{{with .job}}{{.Title}}{{end}}`, true},
		{`{{with .job}}{{.Unknown}}{{end}}`, false},
		{`{{(index (.steps) .job.Title).Status}}`, true},
		{`{{define "view"}}{{.future.Status}}{{end}}{{template "view" .steps}}`, false},
		{`{{define "view"}}{{.Status}}{{end}}{{template "view" .steps.a}}`, true},
		{`{{`, false},
	} {
		if err := CheckReferences(tc.source, map[string]bool{"job-step": true, "a": true}); (err == nil) != tc.valid {
			t.Errorf("%q valid=%v err=%v", tc.source, tc.valid, err)
		}
	}
}
