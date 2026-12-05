package main

import (
	"context"
	"flag"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/csmith/envflag/v2"
	"github.com/csmith/slogflags"
	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing/transport/http"
	"github.com/imdario/mergo"
	"github.com/shurcooL/githubv4"
	"golang.org/x/oauth2"
)

var (
	checkoutPath = flag.String("checkoutpath", "/data", "Folder to clone repos into")
	skipArchived = flag.Bool("skip-archived", false, "Skip archived repositories after the first run")
	authToken    = flag.String("authtoken", "", "Personal Access token")
	duration     = flag.Duration("duration", 0, "Number of seconds between executions")
	starred      = flag.Bool("starred", false, "Mirror starred repositories")
	test         = flag.Bool("test", false, "Test run only, don't actually clone/update")
)

type Mirror struct {
	ctx         context.Context
	client      *githubv4.Client
	auth        *http.BasicAuth
	login       string
	reposToSync map[Repository]bool
}

type ListRepositories struct {
	User struct {
		Repositories Repositories `graphql:"repositories(first: 100, after: $cursor)"`
	} `graphql:"user(login: $login)"`
}

type ListStarredRepositories struct {
	User struct {
		Repositories Repositories `graphql:"starredRepositories(first: 100, after: $cursor)"`
	} `graphql:"user(login: $login)"`
}

type Repositories struct {
	PageInfo struct {
		EndCursor   *githubv4.String
		HasNextPage bool
	}
	Edges []struct {
		Node Repository
	}
}

type Repository struct {
	NameWithOwner string
	Url           string
	Archived      bool `graphql:"isArchived"`
}

func main() {
	envflag.Parse()
	slogflags.Logger(slogflags.WithSetDefault(true))
	if *authToken == "" || *checkoutPath == "" {
		flag.Usage()
		return
	}

	mirror := &Mirror{
		ctx: context.Background(),
		client: githubv4.NewClient(oauth2.NewClient(context.Background(), oauth2.StaticTokenSource(
			&oauth2.Token{AccessToken: *authToken},
		))),
		auth: &http.BasicAuth{
			Username: "authToken", //Anything but blank
			Password: *authToken,
		},
		reposToSync: make(map[Repository]bool),
	}
	user, err := mirror.getUser()
	if err != nil {
		slog.Error("Unable to get username", "error", err)
		os.Exit(1)
	}
	mirror.login = user

	if *duration < time.Minute {
		if err = mirror.updateOrCloneRepos(); err != nil {
			slog.Error("Error mirroring repos", "error", err)
			os.Exit(1)
		}
		return
	}
	for {
		slog.Info("Mirroring repositories", "interval", *duration)
		if err = mirror.updateOrCloneRepos(); err != nil {
			slog.Error("Error mirroring repos", "error", err)
			os.Exit(1)
		}
		time.Sleep(*duration)
	}
}

func (m *Mirror) updateOrClone(repo Repository) (bool, error) {
	if *skipArchived && m.reposToSync[repo] && repo.Archived {
		slog.Debug("Skipping sync", "url", repo.Url)
		return true, nil
	}
	if _, err := os.Stat(filepath.Join(*checkoutPath, repo.NameWithOwner)); err == nil {
		slog.Debug("Updating", "url", repo.Url)
		if !*test {
			return false, m.update(repo)
		}
		return false, nil
	} else {
		slog.Debug("Cloning", "url", repo.Url)
		if !*test {
			return false, m.clone(repo)
		}
		return false, nil
	}
}

func (m *Mirror) updateOrCloneRepos() error {
	slog.Info("Retrieving repository list")
	slog.Debug("Getting normal repositories")
	repos := m.getRepos()
	err := mergo.Merge(&m.reposToSync, &repos)
	if err != nil {
		slog.Error("Unable to merge repos", "error", err)
	}
	if *starred {
		slog.Debug("Getting starred repos")
		repos = m.getStarredRepos()
		err = mergo.Merge(&m.reposToSync, &repos)
		if err != nil {
			slog.Error("Unable to merge starred repos", "error", err)
		}
	}

	slog.Info("Started mirroring", "repositories", len(m.reposToSync))
	numSkips := 0
	numErrors := 0
	for repo := range m.reposToSync {
		skipped, err := m.updateOrClone(repo)
		if *test || err == nil {
			m.reposToSync[repo] = true
		} else {
			numErrors++
		}
		if skipped {
			numSkips++
		}
	}
	slog.Info("Finished mirroring", "repositories", len(m.reposToSync), "errors", numErrors, "skipped", numSkips)
	return nil
}

func (m *Mirror) getRepos() map[Repository]bool {
	q := ListRepositories{}
	variables := map[string]any{
		"login":  githubv4.String(m.login),
		"cursor": (*githubv4.String)(nil),
	}
	allRepos := make(map[Repository]bool)
	for {
		err := m.client.Query(m.ctx, &q, variables)
		if err != nil {
			slog.Error("Unable to query for repositories", "error", err)
			return nil
		}
		for index := range q.User.Repositories.Edges {
			allRepos[q.User.Repositories.Edges[index].Node] = false
		}
		if !q.User.Repositories.PageInfo.HasNextPage {
			break
		}
		variables["cursor"] = q.User.Repositories.PageInfo.EndCursor
	}
	return allRepos
}

func (m *Mirror) getStarredRepos() map[Repository]bool {
	q := ListStarredRepositories{}
	variables := map[string]any{
		"login":  githubv4.String(m.login),
		"cursor": (*githubv4.String)(nil),
	}
	allRepos := make(map[Repository]bool)
	for {
		err := m.client.Query(m.ctx, &q, variables)
		if err != nil {
			slog.Error("Unable to query for repositories", "error", err)
			return nil
		}
		for index := range q.User.Repositories.Edges {
			allRepos[q.User.Repositories.Edges[index].Node] = false
		}
		if !q.User.Repositories.PageInfo.HasNextPage {
			break
		}
		variables["cursor"] = q.User.Repositories.PageInfo.EndCursor
	}
	return allRepos
}

func (m *Mirror) clone(repo Repository) error {
	_, err := git.PlainClone(filepath.Join(*checkoutPath, repo.NameWithOwner), false, &git.CloneOptions{
		URL:  repo.Url,
		Tags: git.AllTags,
		Auth: m.auth,
	})
	if err != nil {
		slog.Error("Error cloning", "repo", repo.NameWithOwner, "error", err)
		return err
	}
	return nil
}

func (m *Mirror) update(repo Repository) error {
	gitRepo, err := git.PlainOpen(filepath.Join(*checkoutPath, repo.NameWithOwner))
	if err != nil {
		slog.Error("Open error", "repo", repo.NameWithOwner, "error", err)
		return err
	}
	workTree, err := gitRepo.Worktree()
	if err != nil {
		slog.Error("Worktree error", "repo", repo.NameWithOwner, "error", err)
		return err
	}
	err = gitRepo.Fetch(&git.FetchOptions{
		Tags:  git.AllTags,
		Force: true,
		Auth:  m.auth,
	})
	if err != nil && err == git.NoErrAlreadyUpToDate {
		return nil
	}
	if err != nil && err != git.NoErrAlreadyUpToDate {
		slog.Error("Fetch error", "repo", repo.NameWithOwner, "error", err)
		return err
	}
	err = workTree.Pull(&git.PullOptions{
		Force: true,
		Auth:  m.auth,
	})
	if err == nil {
		return nil
	}
	if err != git.ErrNonFastForwardUpdate {
		slog.Error("Pull error", "repo", repo.NameWithOwner, "error", err)
		return err
	}
	err = workTree.Reset(&git.ResetOptions{
		Mode: git.HardReset,
	})
	if err != nil {
		slog.Error("Reset error", "repo", repo.NameWithOwner, "error", err)
		return err
	}
	return nil
}

func (m *Mirror) getUser() (string, error) {
	var q struct {
		Viewer struct {
			Login string
		}
	}
	err := m.client.Query(context.Background(), &q, nil)
	if err != nil {
		return "", err
	}
	return q.Viewer.Login, nil
}
