package commands

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

// classLanguageSources holds one file per class-based edge language. Each has
// a method called by another method of its own class, and a method nobody
// calls. Names differ per language because a bare call resolves to any lone
// method of that name in the language family.
var classLanguageSources = []struct {
	file, callee, caller, idle, source string
}{
	{"Sample.java", "javaHelper", "javaRun", "javaIdle", `class Sample {
    void javaHelper() {
        System.out.println("help");
    }

    void javaRun() {
        javaHelper();
    }

    void javaIdle() {
        System.out.println("idle");
    }
}
`},
	{"Sample.cs", "CsHelper", "CsRun", "CsIdle", `class Sample
{
    void CsHelper()
    {
        System.Console.WriteLine("help");
    }

    void CsRun()
    {
        CsHelper();
    }

    void CsIdle()
    {
        System.Console.WriteLine("idle");
    }
}
`},
	{"Sample.kt", "ktHelper", "ktRun", "ktIdle", `class Sample {
    fun ktHelper() {
        println("help")
    }

    fun ktRun() {
        ktHelper()
    }

    fun ktIdle() {
        println("idle")
    }
}
`},
}

// TestCallersAnswerForJavaCSharpAndKotlin defends epic 28 AC2: on an index
// built through the registered chunkers, callers on a Java, C# or Kotlin
// method names its same-file caller, and a method nobody calls gets "recorded
// in the call graph", not "not indexed for edges". Before these chunkers
// recorded edges, both questions answered "not indexed for edges", which is
// the answer that had to stop being true for these three languages.
func TestCallersAnswerForJavaCSharpAndKotlin(t *testing.T) {
	dir := newWorkspace(t)
	useEmbedder(t, newFakeEmbedder(t))
	for _, src := range classLanguageSources {
		writeFile(t, filepath.Join(dir, src.file), src.source)
	}
	runIndexIn(t, ".", indexOpts{skipCalibration: true})

	for _, src := range classLanguageSources {
		got := captureStdout(t, func() {
			if err := runCallers(context.Background(), src.callee, false, false, false); err != nil {
				t.Fatalf("callers %s: %v", src.callee, err)
			}
		})
		for _, want := range []string{"1 caller(s) of " + src.callee, src.file, src.caller} {
			if !strings.Contains(got, want) {
				t.Errorf("callers of %s lacks %q:\n%s", src.callee, want, got)
			}
		}

		empty := captureStdout(t, func() {
			if err := runCallers(context.Background(), src.idle, false, false, false); err != nil {
				t.Fatalf("callers %s: %v", src.idle, err)
			}
		})
		if !strings.Contains(empty, "recorded in the call graph") || strings.Contains(empty, "not indexed for edges") {
			t.Errorf("callers of uncalled %s = %q, want \"recorded in the call graph\" without \"not indexed for edges\"", src.idle, empty)
		}
	}
}
