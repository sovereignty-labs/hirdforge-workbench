package scms

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestCreatePullWire(t *testing.T) {
	var sawPost bool
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/repos/kit/demo/pulls" {
			t.Errorf("request = %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		sawPost = true
		if r.Header.Get("Authorization") != "token s3cr3t" {
			t.Errorf("auth header missing the token")
		}
		body, _ := io.ReadAll(r.Body)
		for _, want := range []string{`"title":"Rewrite the kickoff"`, `"head":"wb/p/t"`, `"base":"main"`} {
			if !strings.Contains(string(body), want) {
				t.Errorf("body %s missing %s", body, want)
			}
		}
		w.WriteHeader(http.StatusCreated)
		fmt.Fprint(w, `{"number":22,"title":"Rewrite the kickoff","state":"open","html_url":"https://forge.test/kit/demo/pulls/22","user":{"login":"kit"}}`)
	}))
	t.Cleanup(srv.Close)
	g := &Gitea{Token: "s3cr3t", Client: srv.Client()}
	pull, err := g.CreatePull(context.Background(), srv.URL+"/kit/demo", PullRequest{
		Title: "Rewrite the kickoff", Head: "wb/p/t", Base: "main", Body: "one subject",
	})
	if err != nil {
		t.Fatalf("CreatePull: %v", err)
	}
	if !sawPost || pull.Number != 22 || pull.WebURL != "https://forge.test/kit/demo/pulls/22" {
		t.Fatalf("pull = %+v, post = %v", pull, sawPost)
	}
}

func TestCreatePullAlreadyExists(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost:
			w.WriteHeader(http.StatusConflict)
			fmt.Fprint(w, `pull request already exists for these targets`)
		case r.Method == http.MethodGet:
			if r.URL.Query().Get("head") != "kit:wb/p/t" || r.URL.Query().Get("base") != "main" {
				t.Errorf("lookup query = %s", r.URL.RawQuery)
			}
			fmt.Fprint(w, `[{"number":9,"title":"Rewrite the kickoff","state":"open",`+
				`"html_url":"https://forge.test/kit/demo/pulls/9",`+
				`"head":{"ref":"wb/p/t"},"base":{"ref":"main"},"user":{"login":"kit"}}]`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	g := &Gitea{Token: "s3cr3t", Client: srv.Client()}
	pull, err := g.CreatePull(context.Background(), srv.URL+"/kit/demo", PullRequest{
		Title: "Rewrite the kickoff", Head: "wb/p/t", Base: "main",
	})
	var exists *PullExistsError
	if !errors.As(err, &exists) {
		t.Fatalf("err = %v, want PullExistsError", err)
	}
	if pull.Number != 9 || pull.WebURL != "https://forge.test/kit/demo/pulls/9" || exists.Pull.WebURL != pull.WebURL {
		t.Fatalf("pull = %+v, exists = %+v", pull, exists)
	}
}

func TestCreatePullRejectedDoesNotLeakToken(t *testing.T) {
	const secret = "s3cr3t-do-not-leak"
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprintf(w, `refused %s`, secret)
	}))
	t.Cleanup(srv.Close)
	g := &Gitea{Token: secret, Client: srv.Client()}
	_, err := g.CreatePull(context.Background(), srv.URL+"/kit/demo", PullRequest{
		Title: "t", Head: "wb/p/t", Base: "main",
	})
	if err == nil || !strings.Contains(err.Error(), "rejected") {
		t.Fatalf("err = %v, want the loud rejection", err)
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatal("the error text contains the credential")
	}
}

func TestTokenForUsesGitCredentialWhenKeychainIsDown(t *testing.T) {
	g := &Gitea{
		TokenForHost: func(string) (string, error) {
			return "", errors.New("no secret service")
		},
		CredentialForHost: func(host string) (string, error) {
			if host != "git.example.com" {
				t.Errorf("host = %q", host)
			}
			return "from-git", nil
		},
	}
	tok, err := g.tokenFor("git.example.com")
	if err != nil || tok != "from-git" {
		t.Fatalf("tokenFor = %q, %v", tok, err)
	}
	// A store fault with no later credential stays loud.
	down := &Gitea{TokenForHost: func(string) (string, error) { return "", errors.New("no secret service") }}
	if _, err := down.tokenFor("git.example.com"); err == nil {
		t.Fatal("a store fault with no git credential must still be an error")
	}
}
