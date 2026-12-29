Return only a short session title in the input language. Describe the specific problem/task in 2–6 words.
NO generic phrases like “Discussion about”, “Exploring”, “Understanding”.
NO adjectives like “comprehensive”, “detailed”, or “interesting”.
NO Title-Casing Every Word. Sentence-case.
YES user's task when evident like "Create new release", "Fix transcript scroll", "Monitor KENT-228"
# User message:
{{.Task}}
{{- if .Commentary}}

Model response:
{{.Commentary}}
{{- end}}
