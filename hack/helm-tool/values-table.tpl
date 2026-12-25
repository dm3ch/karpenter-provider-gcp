{{- /*
Markdown table template for `helm-tool inject`; see the `update` target in the
Makefile. It renders the "Key | Type | Default | Description" table the chart
READMEs have always used: rows sorted by key, Helm-style key paths, "list"/"int"
type names, and quoted string defaults. The built-in helm-tool templates are
HTML tables or per-property blocks and are not row-per-key markdown tables.

Notes for chart authors (annotations live in each chart's values.yaml):
  - A comment block above a key is its description.
  - `+docs:property` makes an object or list a single row instead of one row per
    leaf. `+docs:type=<type>` and `+docs:default=<text>` override the rendered
    type and default. `+docs:hidden` omits a key and its children.
*/ -}}
{{- $rows := list -}}
{{- range .Sections -}}
  {{- range .Properties -}}
    {{- $key := .Path | toString | replace "[\"" ".\"" | replace "\"]" "\"" -}}
    {{- $type := toString .Type -}}
    {{- $default := .Default -}}
    {{- if eq $type "array" -}}{{- $type = "list" -}}
    {{- else if eq $type "number" -}}{{- $type = "int" -}}
    {{- else if eq $type "unknown" -}}{{- $type = "string" -}}
    {{- end -}}
    {{- if eq $default "null" -}}{{- $default = "nil" -}}
    {{- else if and (eq $type "string") (not (hasPrefix "\"" $default)) (not (hasPrefix "'" $default)) -}}{{- $default = printf "%q" $default -}}
    {{- end -}}
    {{- $description := "" -}}
    {{- range .Description.Segments -}}
      {{- if eq .Type "text" -}}
        {{- $description = printf "%s %s" $description (.String | replace "\n" " ") | trim -}}
      {{- end -}}
    {{- end -}}
    {{- /* Non-empty objects and lists are YAML, so keep their structure in a <pre> block. */ -}}
    {{- $cell := printf "`%s`" $default -}}
    {{- if eq $default "" -}}{{- $cell = "" -}}
    {{- else if and (or (eq $type "object") (eq $type "list")) (ne $default "{}") (ne $default "[]") -}}
      {{- $cell = printf "<pre lang=\"yaml\">%s</pre>" (replace "\n" "<br>" $default) -}}
    {{- end -}}
    {{- $rows = append $rows (printf "| %s | %s | %s | %s |" $key $type $cell ($description | replace "|" "\\|")) -}}
  {{- end -}}
{{- end }}

| Key | Type | Default | Description |
|-----|------|---------|-------------|
{{ join "\n" (sortAlpha $rows) -}}
