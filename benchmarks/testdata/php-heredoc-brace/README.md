# PHP heredoc `{` line: slow error parse on gotreesitter v0.58.0

A reduction of composer `src/Composer/Autoload/AutoloadGenerator.php` at `0dfa8b4`, whose v0.58.0 parse takes 49 s and returns an error tree (v0.13.4: 0.3 s, no error). [docs/gotreesitter-parse-loss.md](../../../docs/gotreesitter-parse-loss.md) has the measurements and how the reduction was made.

The trigger is a heredoc (not a nowdoc) with a body line holding only `{` after some other body line. All three files are valid PHP.

| File | What it is | v0.13.4 | v0.58.0 |
|---|---|---|---|
| `minimal.php` | the trigger alone | no error | error tree |
| `slow.php` | the trigger in method `f`, then 40 plain methods in the same class | 0.013 s, no error, 42 named chunks | 1.4 s, error tree, no named chunks |
| `control.php` | `slow.php` with the `{` line changed to `b` | 0.012 s, no error | 0.005 s, no error |

These are documented fixtures, not tests: `go build`, `go vet` and `go test ./...` skip `testdata` directories, so CI never parses them. Check them by hand with `chunk-audit`:

```bash
go run ./benchmarks/cmd/chunk-audit -dir benchmarks/testdata/php-heredoc-brace \
  minimal.php slow.php control.php | grep -E '^(gotreesitter|====|has_error|reason=)'
```

On v0.58.0 `minimal.php` and `slow.php` print `has_error=true` and `reason="parse_failed"`, and `control.php` prints `has_error=false`. To compare with v0.13.4, build `chunk-audit` with a `-modfile` copy pinned to v0.13.4 as the docs page shows.
