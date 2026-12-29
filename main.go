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
	runPattern := flag.String("run", "", "run repos or packages (org/repo/subdir) whose name matches this regexp")
	parallelism := flag.Int("parallel", 2, "max number of goroutines running compiler at any time")
	wasip1 := flag.Bool("wasip1", false, "run tests on wasip1")
	wasip2 := flag.Bool("wasip2", false, "run tests on wasip2")
	wasip3 := flag.Bool("wasip3", false, "run tests on wasip3")
	wizer := flag.Bool("wizer", false, "run wizer on wasi output")
	gc := flag.String("gc", "precise", "use this garbage collector")
	keepGoing := flag.Bool("k", false, "keep going after a failed test, logging all failures at the end")
	verbose := flag.Bool("v", false, "print verbose output and pass -v to tinygo test")
	noUpdate := flag.Bool("no-update", false, "don't update repos")
	buildOnly := flag.Bool("build", false, "only compile the test binaries (tinygo test -c), don't run them")
	compileOpts := flag.String("compile-opts", "", "extra compilation options for the compiler")
	extraTags := flag.String("tags", "", "extra build tags for every package, separated by spaces")
	noClean := flag.Bool("no-clean", false, "don't run tinygo clean before testing")

	flag.Parse()

	configDir := "."
	if abs, err := filepath.Abs(*configYaml); err == nil {
		configDir = filepath.Dir(abs)
	}

	repos, err := loadRepos(*configYaml)
	if err != nil {
		log.Fatalf("unable to load repo configuration: %v", err)
	}

	var countSubdir, countRepo, countNoTests, failures, pending, countFinished int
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
			if re.MatchString(repo.Repo) {
				filtered = append(filtered, repo)
				continue
			}
			// Keep only the subdirs whose package name matches.
			var subdirs []Subdir
			for _, sd := range repo.Subdirs {
				if re.MatchString(repo.pkgName(sd)) {
					subdirs = append(subdirs, sd)
				}
			}
			if len(subdirs) == 0 {
				continue
			}
			repo.Skip = "true"
			repo.Subdirs = subdirs
			filtered = append(filtered, repo)
		}
		repos = filtered
	}
	wasi := *wasip1 || *wasip2 || *wasip3
	var totalPkgs int
	for _, repo := range repos {
		totalPkgs += len(repo.packages(wasi))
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

	// Called from worker goroutines, so guarded by a mutex.
	var startMu sync.Mutex
	var countStarted int
	onStart := func(j job) {
		if j.pkg == "" {
			return
		}
		startMu.Lock()
		defer startMu.Unlock()
		countStarted++
		log.Printf("starting package %d/%d %s", countStarted, totalPkgs, j.pkg)
	}

	onResult := func(r result) {
		pending--
		countFinished++
		log.Printf("finished package %d/%d %s", countFinished, totalPkgs, r.job.pkg)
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
			countRepo++
		}
	}

	// Workspace setup and cleanup.
	goos := newCommander(*parallelism)
	goos.onStart = onStart
	if !*noClean {
		goos.Run(*compiler, "clean")
	}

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
		if wasi && repo.skipAllWASI() {
			log.Printf("skipping non-wasi package %v", repo.Repo)
			continue
		}
		dirs := repo.dirs()
		if len(dirs) == 0 {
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
		if *extraTags != "" {
			tags += " " + *extraTags
		}

		state := &moduleState{}
		modules[repo.Repo] = state

		for _, subdir := range dirs {
			if wasi && subdir.SkipWASI == "true" {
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
			if *verbose {
				cmd = append(cmd, "-v")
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
			j := goos.Job(repo.Repo, !*keepGoing, *verbose, *compiler, cmd...)
			j.pkg = repo.pkgName(subdir)
			goos.Submit(j, onResult)
			goos.Chdir(repoBase)
		}
		state.queued = true
		if state.outstanding == 0 {
			countRepo++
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
	// SkipWASIAll skips the root and all subdirs on WASI.
	SkipWASIAll bool
}

// skipAllWASI reports whether no package of this repo runs on WASI.
func (t T) skipAllWASI() bool {
	return t.SkipWASIAll || (t.SkipWASI == "true" && len(t.Subdirs) == 0)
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

// dirs returns the enabled root package and subdirectories.
func (t T) dirs() []Subdir {
	var dirs []Subdir
	if t.Skip != "true" {
		dirs = append(dirs, Subdir{Pkg: t.Repo, Skip: t.Skip, SkipWASI: t.SkipWASI})
	}
	for _, subdir := range t.Subdirs {
		if subdir.SkipIssue == 0 {
			dirs = append(dirs, subdir)
		}
	}
	return dirs
}

// packages returns the names of the packages that will be tested.
func (t T) packages(wasi bool) []string {
	if wasi && t.skipAllWASI() {
		return nil
	}
	var pkgs []string
	for _, sd := range t.dirs() {
		if wasi && sd.SkipWASI == "true" {
			continue
		}
		pkgs = append(pkgs, t.pkgName(sd))
	}
	return pkgs
}

func (t T) pkgName(sd Subdir) string {
	if sd.Pkg == t.Repo {
		return t.Repo
	}
	return t.Repo + "/" + sd.Pkg
}

type Subdir struct {
	Pkg      string
	SkipWASI string
	Skip     string
	// SkipIssue identifies the TinyGo issue blocking this package.
	SkipIssue     int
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
	dirs := repo.dirs()
	if repo.Skip != "true" || len(dirs) == 0 {
		return false
	}
	for _, sd := range dirs {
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
