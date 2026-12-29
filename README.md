# tinygo-test-corpus
run a test corpus against tinygo

Set `skipissue` on a `subdirs` entry in `repos.yaml` to exclude the package
while recording the TinyGo issue that blocks it. Remove `skipissue` when the issue is resolved.

```yaml
- repo: owner/project
  subdirs:
    - pkg: blocked/subdir
      skipissue: 1234
```

Use `skip` to exclude individual tests by name while keeping the package in the run.
