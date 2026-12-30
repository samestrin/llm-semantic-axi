# What the gotreesitter v0.58.0 parse errors cost

gotreesitter v0.58.0 parses some valid C++ and PHP files as error trees that v0.13.4 parsed cleanly. A file with an error tree is not dropped: the fallback wrapper keeps the named chunks the walk still found and covers the rest with text windows, so no line is lost. What can be lost is a **named chunk**: a function, method, class or struct that search and `callers` can address by name. This page counts those losses file by file, and measures the one PHP file whose untimed parse takes 49 seconds but stops after 5.063 seconds at the current index path's budget.

The v0.13.4 and v0.58.0 comparisons below were taken on 2026-12-09 at `40d260f`, with go1.25.14 on linux/amd64 and 4 CPUs. The real-index-path section records its own date and revision.

## How it was measured

The same tools were built twice, once against the pinned v0.58.0 and once against v0.13.4 through a `-modfile` copy, so the chunker code is identical and only the grammar differs:

```bash
S="$PAPERCLIP_RUN_SCRATCH_DIR"
cp go.mod "$S/go-v13.mod"; cp go.sum "$S/go-v13.sum"
go get -modfile="$S/go-v13.mod" github.com/odvcencio/gotreesitter@v0.13.4
go build -o "$S/bin/pe58" ./benchmarks/cmd/parse-errors
go build -o "$S/bin/ca58" ./benchmarks/cmd/chunk-audit
go build -modfile="$S/go-v13.mod" -o "$S/bin/pe13" ./benchmarks/cmd/parse-errors
go build -modfile="$S/go-v13.mod" -o "$S/bin/ca13" ./benchmarks/cmd/chunk-audit
```

The corpora are the commits [`benchmarks/cmd/edge-audit/corpora.json`](../benchmarks/cmd/edge-audit/corpora.json) pins: nlohmann/json at `0d64be771432e05b25eca119918c666cf8e9aa0e` and composer/composer at `0dfa8b4c744906792f76e045b803b8587b55972f`, each cloned into `$S/json` and `$S/composer`.

A named chunk is any chunk the fallback wrapper returns with a type other than `file`. `file` chunks are the text windows.

## C++: the 16 files that flipped

`parse-errors -cpp json -files` selects the same 300 files under both versions (list SHA-256 `2fc0946bfc4c8a63e973443adecbb11f9fc978a44be74197c248744bb1a99942`). v0.13.4 reports 24 errored files and v0.58.0 reports 40. All 24 of the v0.13.4 files still error on v0.58.0, so exactly 16 files flipped from clean to errored, all under `docs/mkdocs/docs/examples/`.

`chunk-audit -dir json <file>` was run on all 16 under both versions:

| File (`docs/mkdocs/docs/examples/`) | Lines | Named chunks v0.13.4 | Named chunks v0.58.0 | Text windows v0.58.0 | Named chunks lost |
|---|---:|---:|---:|---:|---|
| `basic_json__CompatibleType.cpp` | 214 | 1 | 0 | 5 | **yes**: function `main` |
| `basic_json_document__load.cpp` | 52 | 1 | 1 | 1 | no |
| `from_json__default_constructible.cpp` | 37 | 3 | 3 | 3 | no |
| `from_json__non_default_constructible.cpp` | 53 | 6 | 6 | 3 | no |
| `get__PointerType.cpp` | 21 | 1 | 1 | 1 | no |
| `get_ptr.cpp` | 21 | 1 | 1 | 1 | no |
| `get_ref.cpp` | 27 | 1 | 1 | 1 | no |
| `is_json_view.cpp` | 34 | 3 | 2 | 1 | **yes**: struct `person` |
| `nlohmann_define_derived_type_intrusive_macro.cpp` | 36 | 4 | 4 | 3 | no |
| `nlohmann_define_type_intrusive_explicit.cpp` | 62 | 4 | 4 | 2 | no |
| `nlohmann_define_type_intrusive_with_default_explicit.cpp` | 57 | 4 | 4 | 2 | no |
| `nlohmann_define_type_non_intrusive_explicit.cpp` | 55 | 4 | 4 | 2 | no |
| `nlohmann_define_type_non_intrusive_with_default_explicit.cpp` | 55 | 6 | 6 | 2 | no |
| `object_t.cpp` | 10 | 1 | 1 | 1 | no |
| `parse_error_position.cpp` | 42 | 2 | 1 | 1 | **yes**: function `line_column` |
| `parse_error_position_diagnostic.cpp` | 46 | 2 | 1 | 1 | **yes**: function `line_column` |
| **Total** | | **44** | **40** | **30** | 4 files, 4 chunks |

Four of the 16 files lost a named chunk, 4 of 44 named chunks in all. The other 12 kept every named chunk under the same name and type; their error spans became text windows. The lost code is not gone: in every file `chunk-audit` marks no line `UNCOVERED` on v0.58.0, because the windows cover it. It is findable by text, but not by name, and it has no call edges.

On v0.13.4 the same files show 3 to 26 `UNCOVERED` lines each. Those are `#include`, `using` and macro lines outside any function, which no chunker emits on a clean parse. That is how every clean C++ file is chunked under either version (`array.cpp`, clean on v0.58.0, shows the same three lines), not a v0.13.4 defect.

## C++: the constructs behind the four lost chunks

I reduced each file on 2026-12-28 at `ecc9a24`, using go1.25.14 on linux/amd64 and the two parser builds described above. Each snippet below is the complete parse input; includes and type declarations are unnecessary because this is a parse-only reproduction. Every snippet produces `HasError=true` and `ParseStoppedEarly=false` on v0.58.0, and `HasError=false` on v0.13.4.

### `basic_json__CompatibleType.cpp`: a `std::map` declaration with a qualified key type

The trigger is `std::string` as the first template argument of a `std::map` variable declaration. The nested brace initializers, container values, output statements and other declarations can all be removed. In the original file the declaration is local to `main`; the global declaration below is the smallest form and is enough to produce the error tree. An otherwise identical `std::map<int, int>` declaration is clean on v0.58.0.

```cpp
std::map<std::string, int> values;
```

That error prevents v0.58.0 from returning function `main`; v0.13.4 returns it.

### `is_json_view.cpp`: two independent triggers

Line 16's `enable_if` reduces to a qualified trait with two template arguments in the first argument of a qualified `std::enable_if` type. The particular `std::is_same` trait is incidental: an arbitrary `foo::bar<int, int>::value` produces the same result. The `is_json_view` trait, `||` expression, function template and namespace are unnecessary. `std::enable_if<true, int>::type value;` is clean on both versions.

```cpp
std::enable_if<foo::bar<int, int>::value, int>::type value;
```

Line 32 is a second, independent trigger: an explicitly qualified template argument to `get`. It still errors with line 16 removed, and reduces to:

```cpp
auto p = r.get<ns::person>();
```

The unqualified control `auto p = r.get<person>();` is clean on both versions. The full file becomes clean on v0.58.0 only when both lines 16 and 32 are removed.

Line 16 is the trigger that costs struct `person`: deleting only that line restores `person`, `from_json` and `main`, despite the remaining line-32 error. Deleting only line 32 leaves `person` absent. v0.13.4 returns all three named chunks from the unmodified file.

### `parse_error_position.cpp`: a qualified first template argument in a `std::pair` return type

The error is already in `line_column`'s return type. Its parameters, body, loop and return statement can be removed, and the second `std::size_t` can be replaced with `int`. The qualified first argument matters: `std::pair<size_t, int> f();` and `std::pair<int, std::size_t> f();` are both clean on v0.58.0.

```cpp
std::pair<std::size_t, int> line_column();
```

The full function definition is returned by v0.13.4 but not by v0.58.0; `main` survives on both.

### `parse_error_position_diagnostic.cpp`: the same `std::pair` return type

This file has the same `line_column` signature and the same trigger, independently verified with the same one-line input:

```cpp
std::pair<std::size_t, int> line_column();
```

`JSON_DIAGNOSTIC_POSITIONS`, the diagnostic calls, parameters and function body are irrelevant to the parse error. As in the non-diagnostic example, v0.58.0 loses `line_column` and keeps `main`; v0.13.4 keeps both.

## PHP: composer `AutoloadGenerator.php`

`src/Composer/Autoload/AutoloadGenerator.php` (1,470 lines, 54,959 bytes) is the one PHP file that flips. The historical measurements below use a throwaway probe that calls `Parser.SetTimeoutMicros` directly on a `gotreesitter.NewParser(grammars.PhpLanguage())`, because they predate the budget in `ParseSource`. The probe also times `NewPHPChunker().Chunk` on the same file, with no timeout, as the index called it at `40d260f`. The probe source is at the end of this page; the next section confirms the now-current index path.

| Run | Parse wall time | `ParseStopReason` | `RetryStopReason` | `ParseStoppedEarly` | root `HasError` | root `EndByte` |
|---|---:|---|---|---|---|---:|
| v0.13.4, timeout off | 0.321 s | `accepted` | (not in v0.13.4) | false | false | 54959 |
| v0.58.0, timeout off | 49.007 s | `accepted` | `none` | false | true | 54959 |
| v0.58.0, `SetTimeoutMicros(1000000)` | 1.009 s | `accepted` | `timeout` | false | true | 54959 |
| v0.58.0, `SetTimeoutMicros(5000000)` | 5.035 s | `accepted` | `timeout` | false | true | 54959 |

What this shows:

- **The stall is the parse itself.** `PHPChunker.Chunk` took 47.9 s on v0.58.0, which is the untimed parse. Almost nothing runs after it. A timeout inside the parse bounds the whole stall.
- **The timeout fires in the retry passes, not the first pass.** With the timeout on, `ParseStopReason` stays `accepted` and `ParseStoppedEarly` stays false; only `RetryStopReason` says `timeout`. A budget check that reads `ParseStopReason` alone would never see this file stopped. The returned tree still spans the whole file (`EndByte` 54959) and still has an error, so today's `TreeError` already reports it as `ErrParseTree`.
- **Named chunks lost: 7 of 28.** v0.13.4 gives class `AutoloadGenerator`, 26 methods and function `composerRequire`. v0.58.0 gives 21 chunks and 30 text windows. The class and `getStaticFile`, `parseAutoloadsType`, `getFileIdentifier`, `filterPackageMap`, `sortPackageMap` and `composerRequire` are gone. The 21 that remain are typed `function`, not `method`, because the class around them is no longer recognised.

## The budget through the real index path

On 2026-12-25, main `53057b1`, go1.25.14 on linux/amd64 with `GOMAXPROCS=4`, I checked out composer at the pinned `0dfa8b4c744906792f76e045b803b8587b55972f` and ran the real index comparison over the bytewise-first 300 PHP files, with the loopback hash embedder:

```bash
S="$PAPERCLIP_RUN_SCRATCH_DIR"
go run ./benchmarks/cmd/index-cost \
  -old "$S/bin/llm-semantic-v013" -new "$S/capture-new.sh" \
  -out "$S/index-cost-capture" -php "$S/composer" -warmup 0 -runs 1
```

The old binary was `40d260f` built against v0.13.4 as above. The capture wrapper ran the current v0.58.0 binary unchanged, saved its `index --json` stdout, and read the new SQLite `file_hashes` row before the scratch index was removed. `AutoloadGenerator.php` was the only entry in `fallback_parse_budget_files`; its stored `fallback_reason` was `parse_budget`, not `parse_failed`, and `errors` was empty. The PHP total was **17.065 s**, against the earlier **17.1 s** v0.13.4 baseline; the paired v0.13.4 run in this comparison took 17.657 s. Both builds processed all 300 files.

A scratch probe called the current `treesitter.ParseSource` once on the same checkout's `AutoloadGenerator.php` with:

```bash
cd "$S/parse-probe"
go run -mod=mod . "$S/composer/src/Composer/Autoload/AutoloadGenerator.php"
```

It stopped in **5.063 s** with `ParseStopReason=accepted`, `RetryStopReason=timeout`, and `ErrParseBudget=true`. The real path bounds the parse and classifies it as a budget fallback; no code change is needed for T3's budget condition.

## The heredoc reproduction

Row `7b630373efcc8fae` places the cost after the heredoc that closes at line 1068. Reducing lines 1042 to 1069 (that heredoc, wrapped in a class and method) line by line, keeping every reduction that still errored on v0.58.0, left a single heredoc whose body has a line holding only `{`. Its first line, `class ComposerAutoloaderInit$suffix`, was not needed. The heredocs at lines 1069 to 1100 are not needed either. The trigger is in the `HEADER` heredoc at line 1049:

```php
<?php
$f = <<<H
a
{
H;
```

That is valid PHP (v0.13.4 parses it with no error) and v0.58.0 returns an error tree for it. A bare `{` as the first body line does not trigger it, and neither does `$s {` on one line or a nowdoc (`<<<'H'`).

The error alone is fast. The cost comes from what follows it: with the trigger in one method and N plain methods after it in the same class, the v0.58.0 parse took 0.9 s at 151 lines, 1.3 s at 291, 2.4 s at 571 and 6.7 s at 1,131. That growth is faster than linear; the composer file adds 400 more lines of class after its trigger. The same file with the `{` line changed to `b` parses in milliseconds.

The fixtures are in [`benchmarks/testdata/php-heredoc-brace/`](../benchmarks/testdata/php-heredoc-brace/README.md). Being under `testdata`, they are skipped by `go build`, `go vet` and `go test ./...`, so CI never parses them.

| Fixture | v0.13.4 | v0.58.0 |
|---|---|---|
| `minimal.php` (5 lines) | 0.002 s, no error | 0.003 s, error tree |
| `slow.php` (291 lines) | 0.013 s, no error, 42 named chunks | 1.405 s, error tree, 0 named chunks (4 text windows) |
| `control.php` (`slow.php` with `{` changed to `b`) | 0.012 s, no error, 42 named chunks | 0.005 s, no error, 42 named chunks |

## The probe

Built once per version, in a scratch directory inside the module (it imports an internal package), and deleted after the run. The v0.13.4 build drops only the `RetryStopReason` call, which v0.13.4 does not have; `SetTimeoutMicros` is available and remains in both builds.

```go
package main

import (
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"
	"github.com/samestrin/llm-semantic-axi/v2/internal/semantic/treesitter"
)

func main() {
	timeout := flag.Uint64("timeout", 0, "SetTimeoutMicros value; 0 is off")
	chunk := flag.Bool("chunk", false, "also time PHPChunker.Chunk")
	flag.Parse()
	src, err := os.ReadFile(flag.Arg(0))
	if err != nil {
		panic(err)
	}
	p := gotreesitter.NewParser(grammars.PhpLanguage())
	p.SetTimeoutMicros(*timeout)
	start := time.Now()
	tree, err := p.Parse(src)
	wall := time.Since(start)
	root := tree.RootNode()
	fmt.Printf("timeout_micros=%d wall=%.3fs err=%v ParseStopReason=%s RetryStopReason=%s ParseStoppedEarly=%v HasError=%v EndByte=%d len=%d\n",
		*timeout, wall.Seconds(), err, tree.ParseStopReason(), tree.RetryStopReason(), tree.ParseStoppedEarly(), root.HasError(), root.EndByte(), len(src))
	tree.Release()
	if *chunk {
		start = time.Now()
		chunks, cerr := treesitter.NewPHPChunker().Chunk(flag.Arg(0), src)
		fmt.Printf("chunk wall=%.3fs chunks=%d err=%v\n", time.Since(start).Seconds(), len(chunks), cerr)
	}
}
```

## Draft upstream issue

Copy the title and body below verbatim. The reproductions and numbers are self-contained; filing the issue is left to the owner.

### Title

**C++ error trees and slow PHP heredoc parsing after upgrading from v0.13.4 to v0.58.0**

### Body

On linux/amd64 with go1.25.14, I found valid C++ and PHP inputs that parse cleanly with v0.13.4 but return trees with `RootNode().HasError() == true` on v0.58.0. The PHP case also increases one real file's parse time from 0.321 s to 49.007 s. `ParseStoppedEarly()` is false in these reproductions.

#### Reproduction harness

Save this as `main.go` in a new module. Run `go run . <source-file> cpp` for the C++ inputs and `go run . <source-file> php` for the PHP input after selecting each gotreesitter version with `go get github.com/odvcencio/gotreesitter@v0.58.0` or `go get github.com/odvcencio/gotreesitter@v0.13.4`.

```go
package main

import (
	"fmt"
	"os"

	"github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"
)

func main() {
	src, err := os.ReadFile(os.Args[1])
	if err != nil {
		panic(err)
	}
	lang := grammars.CppLanguage()
	if os.Args[2] == "php" {
		lang = grammars.PhpLanguage()
	}
	tree, err := gotreesitter.NewParser(lang).Parse(src)
	if err != nil {
		panic(err)
	}
	defer tree.Release()
	fmt.Printf("has_error=%t stopped_early=%t\n",
		tree.RootNode().HasError(), tree.ParseStoppedEarly())
}
```

#### Reproduction 1: qualified C++ names, affecting four source files

Each of the following is a complete parse input. Includes and type declarations are intentionally omitted because name resolution is not involved.

`std::map` with a qualified first template argument:

```cpp
std::map<std::string, int> values;
```

A qualified two-argument trait nested inside `std::enable_if` (from line 16 of `is_json_view.cpp`):

```cpp
std::enable_if<foo::bar<int, int>::value, int>::type value;
```

A qualified first template argument in a `std::pair` function return type (this reproduces both `parse_error_position.cpp` and `parse_error_position_diagnostic.cpp`):

```cpp
std::pair<std::size_t, int> line_column();
```

A qualified explicit template argument to `get` (the independent line-32 trigger in `is_json_view.cpp`):

```cpp
auto p = r.get<ns::person>();
```

Results:

| Input | v0.13.4 | v0.58.0 |
|---|---|---|
| `std::map` declaration | `has_error=false` | `has_error=true` |
| qualified trait in `std::enable_if` | `has_error=false` | `has_error=true` |
| `std::pair` return declaration | `has_error=false` | `has_error=true` |
| qualified `get` argument | `has_error=false` | `has_error=true` |

Controls on both versions: `std::map<int, int> values;`, `std::enable_if<true, int>::type value;`, `std::pair<size_t, int> line_column();`, `std::pair<int, std::size_t> line_column();`, and `auto p = r.get<person>();` are all clean. The trait name is not significant: the `enable_if` reduction also errors with `nlohmann::is_json_view<J>::value` or `foo::value` in place of `foo::bar<int, int>::value`. This variable-declaration context differs from the original template parameter list, where the one-argument `nlohmann::is_json_view<J>::value` condition alone is clean.

The map, `enable_if` and pair reductions share a broader shape: a qualified first argument inside a qualified template. The generalized declaration `x::foo<a::b> v;` errors only on v0.58.0, while `foo<a::b, int> v;` is clean on both versions.

These reductions come from nlohmann/json at commit `0d64be771432e05b25eca119918c666cf8e9aa0e`. In a bytewise-sorted 300-file C++ sample, v0.13.4 reports 24 error files and v0.58.0 reports 40. The same 24 still error, so 16 files flip from clean to errored. Four of those 16 lose one named chunk each in my chunker: 4 of their 44 named chunks in total.

| Source file under `docs/mkdocs/docs/examples/` | Construct reduced above | Named chunk present on v0.13.4 but absent on v0.58.0 |
|---|---|---|
| `basic_json__CompatibleType.cpp` | `std::map<std::string, int>` declaration | function `main` |
| `is_json_view.cpp` | qualified trait in `enable_if` on line 16; qualified `get` argument on line 32 | struct `person`; line 16 is the trigger that removes it |
| `parse_error_position.cpp` | `std::pair<std::size_t, int>` return type | function `line_column` |
| `parse_error_position_diagnostic.cpp` | the same return type | function `line_column` |

The other 12 flipped files retain all their named chunks in my chunker. The map reduction does not need any initializer, the `enable_if` reduction does not need the original boolean `||` expression or function template, and the pair reduction does not need parameters or a function body. In the full `is_json_view.cpp`, deleting only line 16 restores `person` despite the remaining line-32 error; deleting only line 32 leaves `person` absent; deleting both lines makes the file clean.

#### Reproduction 2: a heredoc body line containing only `{`

This five-line input is valid PHP:

```php
<?php
$f = <<<H
a
{
H;
```

v0.13.4 parses it without an error in 0.002 s. v0.58.0 returns an error tree in 0.003 s. A bare `{` as the first body line does not trigger the error; neither does a nowdoc (`<<<'H'`).

The error becomes expensive when more class members follow it. In composer/composer at commit `0dfa8b4c744906792f76e045b803b8587b55972f`, `src/Composer/Autoload/AutoloadGenerator.php` (1,470 lines, 54,959 bytes) produces these results:

| Parser and budget | Wall time | `HasError` | `ParseStopReason` | `RetryStopReason` |
|---|---:|---:|---|---|
| v0.13.4, timeout off | 0.321 s | false | `accepted` | not available |
| v0.58.0, timeout off | 49.007 s | true | `accepted` | `none` |
| v0.58.0, `SetTimeoutMicros(1000000)` | 1.009 s | true | `accepted` | `timeout` |
| v0.58.0, `SetTimeoutMicros(5000000)` | 5.035 s | true | `accepted` | `timeout` |

The timeout fires during retry: `ParseStopReason` remains `accepted` and `ParseStoppedEarly()` remains false. The returned root still spans all 54,959 bytes.

A 291-line reproduction with the heredoc trigger followed by plain methods takes 1.405 s and returns an error tree on v0.58.0; v0.13.4 takes 0.013 s and is clean. Changing the heredoc's `{` line to `b` makes the same 291-line input clean and fast on v0.58.0 (0.005 s). With the trigger in one method and N plain methods after it, v0.58.0 takes 0.9 s at 151 lines, 1.3 s at 291, 2.4 s at 571 and 6.7 s at 1,131.

In my downstream chunker, the composer file goes from 28 named chunks on v0.13.4 to 21 on v0.58.0: the class, five methods and one function lose their names. The five-line error-only case and the larger timing case are available at https://github.com/samestrin/llm-semantic-axi/tree/ecc9a24/benchmarks/testdata/php-heredoc-brace/.

Expected behavior: all of these valid inputs parse without ERROR nodes, and the PHP heredoc does not cause the large parse-time growth. Actual behavior: the C++ and PHP inputs produce error trees only on v0.58.0, and the real PHP file takes 49.007 s without a timeout.
