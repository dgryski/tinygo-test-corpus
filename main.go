package main

import (
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"gopkg.in/yaml.v3"
)

const (
	// underscore prefix so go tool excludes corpus directory.
	corpusFolderName = "_corpus"
	dirMode          = 0777
	host             = "github.com"
	hostURL          = "https://" + host
)

func main() {
	configYaml := flag.String("config", "repos.yaml", "yaml of repositories to run")
	compiler := flag.String("compiler", "tinygo", "use this go compiler")
	runPattern := flag.String("run", "", "compiler will run on all repo names matching this pattern (regexp)")
	parallelism := flag.Int("parallel", 2, "max number of goroutines running compiler at any time")
	wasip1 := flag.Bool("wasip1", false, "run tests on wasip1")
	wasip2 := flag.Bool("wasip2", false, "run tests on wasip2")
	wasip3 := flag.Bool("wasip3", false, "run tests on wasip3")
	wizer := flag.Bool("wizer", false, "run wizer on wasi output")
	gc := flag.String("gc", "precise", "use this garbage collector")
	keepGoing := flag.Bool("k", false, "keep going after a failed test, logging all failures at the end")
	verbose := flag.Bool("v", false, "print verbose output")
	noUpdate := flag.Bool("no-update", false, "don't update repos")
	buildOnly := flag.Bool("build", false, "only compile the test binaries (tinygo test -c), don't run them")
	compileOpts := flag.String("compile-opts", "", "extra compilation options for the compiler")

	flag.Parse()

	configDir := "."
	if abs, err := filepath.Abs(*configYaml); err == nil {
		configDir = filepath.Dir(abs)
	}

	repos, err := loadRepos(*configYaml)
	if err != nil {
		log.Fatalf("unable to load repo configuration: %v", err)
	}

	var countSubdir, countRepo, countNoTests, failures, pending int
	defer func() {
		log.Printf("Finished!\n%d/%d repos tested\n%d passed subdir tests\n", countRepo, len(repos), countSubdir)
	}()

	// Which repos to run.
	re, err := regexp.Compile(*runPattern)
	if err != nil {
		log.Fatal("compiling run regexp:", err)
	}
	if *runPattern != "" {
		// pre-filter the repos list so the progress indicator is correct
		var filtered []T
		for _, repo := range repos {
			if !re.MatchString(repo.Repo) {
				continue
			}
			filtered = append(filtered, repo)
		}
		repos = filtered
	}

	var buildDir string
	if *buildOnly {
		buildDir, err = os.MkdirTemp("", "tinygo-corpus-build")
		if err != nil {
			log.Fatal("creating build output directory: ", err)
		}
		defer os.RemoveAll(buildDir)
	}
	var buildCount int

	var target string
	if *wasip1 {
		target = "wasip1"
		os.Setenv("WASMTIME_BACKTRACE_DETAILS", "1")
	}

	if *wasip2 {
		target = "wasip2"
		os.Setenv("WASMTIME_BACKTRACE_DETAILS", "1")
	}

	if *wasip3 {
		target = "wasip3"
		os.Setenv("WASMTIME_BACKTRACE_DETAILS", "1")
	}

	type moduleState struct {
		outstanding int
		queued      bool
	}
	modules := make(map[string]*moduleState)

	finishModule := func(repo string) {
		countRepo++
		log.Printf("finished module %d/%d %s", countRepo, len(repos), repo)
	}

	// Called from worker goroutines, so guarded by a mutex.
	var startMu sync.Mutex
	startedModules := make(map[string]bool)
	onStart := func(j job) {
		startMu.Lock()
		defer startMu.Unlock()
		if startedModules[j.tag] {
			return
		}
		startedModules[j.tag] = true
		log.Printf("starting module %d/%d %s", len(startedModules), len(repos), j.tag)
	}

	onResult := func(r result) {
		pending--
		if r.err != nil && noTestFiles(r.output) {
			// Nothing to test in this package. Not a failure.
			countNoTests++
			log.Printf("no test files: %s at dir %q", r.job.tag, r.job.dir)
		} else if r.err != nil {
			if r.job.fatal {
				log.Fatalln(r.failure())
			}
			log.Println(r.failure())
			failures++
		} else {
			countSubdir++
			if r.job.verbose {
				log.Printf("%s\ncmd %s at dir %q", r.output, r.job, r.job.dir)
			}
		}
		m := modules[r.job.tag]
		m.outstanding--
		if m.outstanding == 0 && m.queued {
			finishModule(r.job.tag)
		}
	}

	// Workspace setup and cleanup.
	goos := newCommander(*parallelism)
	goos.onStart = onStart
	goos.Run(*compiler, "clean")

	goos.Mkdir(corpusFolderName, dirMode) // force directory creation if not exist.
	_, err = goos.Stat(corpusFolderName)
	if err != nil {
		log.Fatal("reading corpus directory: ", err)
	}
	goos.Chdir(corpusFolderName)
	corpusDir := goos.path

	var extraOpts []string
	if *compileOpts != "" {
		extraOpts = strings.Fields(*compileOpts)
	}

	// Commence testing logic.
	for _, repo := range repos {
		if (*wasip1 || *wasip2 || *wasip3) && repo.SkipWASI == "true" && len(repo.Subdirs) == 0 {
			log.Printf("skipping non-wasi package %v", repo.Repo)
			continue
		}

		goos.Chdir(corpusDir)
		if !*noUpdate {
			goos.cloneOrUpdateRepo(repo.Repo)
		}
		repoBase := filepath.Join(corpusDir, repo.Repo)
		goos.Chdir(repoBase)

		if _, err := goos.Stat("go.mod"); err != nil && !allInNestedModules(repoBase, repo) {
			log.Printf("creating %s/go.mod: running `go mod init`\n", repoBase)
			goos.Run("go", "mod", "init", fmt.Sprintf("%s/%s", host, repo.Repo))
			goos.Run("go", "get", "-t", ".")
		}
		tags := "runtime_asserts"
		if repo.Tags != "" {
			tags += " " + repo.Tags
		}

		state := &moduleState{}
		modules[repo.Repo] = state

		var dirs []Subdir
		if repo.Skip != "true" {
			dirs = append(dirs, Subdir{Pkg: repo.Repo, Skip: repo.Skip, SkipWASI: repo.SkipWASI})
		}
		if len(repo.Subdirs) > 0 {
			dirs = append(dirs, repo.Subdirs...)
		}

		for _, subdir := range dirs {
			if (*wasip1 || *wasip2 || *wasip3) && subdir.SkipWASI == "true" {
				log.Printf("skipping non-wasi package %v/%v", repo.Repo, subdir.Pkg)
				continue
			}
			if subdir.Pkg != repo.Repo {
				goos.Chdir(subdir.Pkg)
			}
			cmd := []string{"test", "-target=" + repo.targetFor(target, configDir), "-gc=" + *gc, "-tags=" + tags}
			if len(extraOpts) != 0 {
				cmd = append(cmd, extraOpts...)
			}

			var stacksize string
			if repo.Stacksize != "" {
				stacksize = repo.Stacksize
			}
			if subdir.Stacksize != "" {
				stacksize = subdir.Stacksize
			}
			if *wasip1 || *wasip2 || *wasip3 {
				if repo.StacksizeWASI != "" {
					stacksize = repo.StacksizeWASI
				}
				if subdir.StacksizeWASI != "" {
					stacksize = subdir.StacksizeWASI
				}
			}
			if stacksize != "" {
				cmd = append(cmd, "-stack-size="+stacksize)
			}

			var skips []string
			if subdir.Skip != "" {
				skips = append(skips, subdir.Skip)
			}
			if subdir.SkipWASI != "" && (*wasip1 || *wasip2 || *wasip3) {
				skips = append(skips, subdir.SkipWASI)
			}
			if len(skips) > 0 {
				cmd = append(cmd, "-skip="+strings.Join(skips, "|"))
			}
			if *wizer {
				cmd = append(cmd, "-wizer-init")
			}
			if *buildOnly {
				// Compile the test binary into a scratch directory and
				// don't run it.
				buildCount++
				cmd = append(cmd, "-c", "-o", filepath.Join(buildDir, fmt.Sprintf("%d.test", buildCount)))
			}
			state.outstanding++
			pending++
			goos.Submit(goos.Job(repo.Repo, !*keepGoing, *verbose, *compiler, cmd...), onResult)
			goos.Chdir(repoBase)
		}
		state.queued = true
		if state.outstanding == 0 {
			finishModule(repo.Repo)
		}
	}
	goos.Drain(pending, onResult)
	if countNoTests > 0 {
		log.Printf("%d packages had no test files.", countNoTests)
	}
	if failures > 0 {
		log.Fatalf("%d failures running tests.", failures)
	}
}

// noTestFiles reports whether the output of a failed tinygo test run only says
// that the package has no test files. With -c, tinygo reports that as an error
// instead of the usual "[no test files]" line.
func noTestFiles(output string) bool {
	return strings.Contains(output, "no test files")
}

type T struct {
	Repo      string
	Tags      string
	Subdirs   []Subdir
	SkipWASI  string
	Skip      string
	Stacksize string
	// StacksizeWASI overrides Stacksize when running on WASI.
	StacksizeWASI string
	// Target maps a built-in target name such as wasip1 to a custom target
	// file. The file is used when the running target has that name. Relative
	// paths are resolved against the directory of the config file.
	Target map[string]string
}

// targetFor returns the target to pass to the compiler for this repo.
func (t T) targetFor(target, configDir string) string {
	file, ok := t.Target[target]
	if !ok || file == "" {
		return target
	}
	if !filepath.IsAbs(file) {
		file = filepath.Join(configDir, file)
	}
	return file
}

type Subdir struct {
	Pkg           string
	SkipWASI      string
	Skip          string
	Stacksize     string
	StacksizeWASI string
}

func loadRepos(f string) ([]T, error) {

	yf, err := os.ReadFile(f)
	if err != nil {
		return nil, err
	}

	var repos []T
	err = yaml.Unmarshal(yf, &repos)
	if err != nil {
		return nil, err
	}

	return repos, nil
}

// allInNestedModules reports whether the repo root is skipped and every
// subdir lives in a module of its own below the root.
func allInNestedModules(repoBase string, repo T) bool {
	if repo.Skip != "true" || len(repo.Subdirs) == 0 {
		return false
	}
	for _, sd := range repo.Subdirs {
		found := false
		for d := filepath.Join(repoBase, sd.Pkg); d != repoBase && len(d) > len(repoBase); d = filepath.Dir(d) {
			if _, err := os.Stat(filepath.Join(d, "go.mod")); err == nil {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}
