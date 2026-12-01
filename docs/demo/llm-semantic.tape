# VHS tape: a real llm-semantic session, under 30 seconds.
# Render from the repository root: vhs docs/demo/llm-semantic.tape
# Needs the release binaries on PATH and a live embedding endpoint; see docs/demo/README.md.
# The index must already exist: the tape runs only the three queries.

Output docs/demo/llm-semantic.gif

Set Shell "bash"
Set FontFamily "JetBrains Mono"
Set FontSize 18
Set Width 1000
Set Height 620
Set Padding 24
Set MarginFill "#1e1e2e"
Set BorderRadius 8
Set Theme "Catppuccin Mocha"
Set TypingSpeed 30ms
Set PlaybackSpeed 1.5

Hide
Type "export PS1='llm-semantic demo $ '" Enter
Type "clear" Enter
Show

Type "llm-semantic --version"
Enter
Sleep 2s

Type 'llm-semantic search "retry embedding requests with backoff" --type method --top 2 --rerank-candidates 10'
Enter
Sleep 10s

Type "clear"
Enter
Type "llm-semantic callers EnrichForEmbedding"
Enter
Sleep 6s
