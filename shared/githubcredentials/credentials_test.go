package githubcredentials

import "testing"

func TestEnvironmentToken(t *testing.T) {
	for _, test := range []struct {
		values map[string]string
		want   *string
	}{
		{map[string]string{}, nil},
		{map[string]string{"GITHUB_TOKEN": "github"}, pointer("github")},
		{map[string]string{"GH_TOKEN": "gh", "GITHUB_TOKEN": "github"}, pointer("gh")},
	} {
		actual := EnvironmentToken(func(name string) (string, bool) { value, ok := test.values[name]; return value, ok })
		if (actual == nil) != (test.want == nil) || actual != nil && *actual != *test.want {
			t.Fatalf("got %v want %v", actual, test.want)
		}
	}
}

func pointer(value string) *string { return &value }
