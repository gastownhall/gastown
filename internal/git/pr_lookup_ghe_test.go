package git

import "testing"

func TestGitHubEnterpriseRemotesAndPullURLs(t *testing.T) {
	t.Setenv("GH_HOST", "")
	for _, remote := range []string{
		"https://acme.ghe.com/acme/app.git",
		"git@acme.ghe.com:acme/app.git",
	} {
		repo, err := githubRepoFromRemoteURL(remote)
		if err != nil || repo != "acme/app" {
			t.Fatalf("githubRepoFromRemoteURL(%q) = %q, %v", remote, repo, err)
		}
		if host := githubHostFromRemoteURL(remote); host != "acme.ghe.com" {
			t.Fatalf("githubHostFromRemoteURL(%q) = %q", remote, host)
		}
	}
	if repo, ok := githubRepoFromPullURL("https://acme.ghe.com/acme/app/pull/42"); !ok || repo != "acme/app" {
		t.Fatalf("githubRepoFromPullURL = %q, %v", repo, ok)
	}
	if _, err := githubRepoFromRemoteURL("https://gitlab.com/owner/repo.git"); err == nil {
		t.Fatal("gitlab remote must not be treated as GitHub")
	}
	if repo, err := githubRepoFromRemoteURL("https://github.com/steveyegge/gastown.git"); err != nil || repo != "steveyegge/gastown" {
		t.Fatalf("github.com remote = %q, %v", repo, err)
	}
}
