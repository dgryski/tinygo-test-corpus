package main

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestSkipSubdirForTinyGoIssue(t *testing.T) {
	path := filepath.Join(t.TempDir(), "repos.yaml")
	err := os.WriteFile(path, []byte(`- repo: owner/project
  skip: true
  subdirs:
    - pkg: blocked
      skipissue: 1234
    - pkg: native
      skipwasi: true
    - pkg: working
      skip: TestKnownFailure
`), 0600)
	if err != nil {
		t.Fatal(err)
	}
	repos, err := loadRepos(path)
	if err != nil {
		t.Fatal(err)
	}
	repo := repos[0]
	if got := repo.packages(false); !reflect.DeepEqual(got, []string{"owner/project/native", "owner/project/working"}) {
		t.Fatalf("native packages = %v", got)
	}
	if got := repo.packages(true); !reflect.DeepEqual(got, []string{"owner/project/working"}) {
		t.Fatalf("WASI packages = %v", got)
	}
	if got := repo.dirs(); len(got) != 2 || got[1].Skip != "TestKnownFailure" {
		t.Fatalf("scheduled directories = %+v", got)
	}
}
