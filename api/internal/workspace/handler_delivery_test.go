package workspace

import "testing"

// TestValidRepositoryName pins the vocabulary accepted for linked repository
// names. The name is interpolated into outbound Gitea API paths, so separators
// and parent-directory names must never be accepted.
func TestValidRepositoryName(t *testing.T) {
	valid := []string{
		"spm-platform",
		"spm_platform",
		"spm.platform",
		"SPM2",
		"a",
	}
	for _, name := range valid {
		if !validRepositoryName(name) {
			t.Errorf("validRepositoryName(%q) = false, want true", name)
		}
	}

	invalid := []string{
		"",
		" ",
		"../admin",
		"..",
		".",
		"org/repo",
		`org\repo`,
		"-leading-hyphen",
		".hidden",
		"name with space",
		"name?query=1",
		"name#fragment",
		"name%2F..%2Fadmin",
		"name\nnewline",
	}
	for _, name := range invalid {
		if validRepositoryName(name) {
			t.Errorf("validRepositoryName(%q) = true, want false", name)
		}
	}
}
