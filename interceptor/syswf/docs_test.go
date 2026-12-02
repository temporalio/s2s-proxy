package syswf

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// Every policy file has a test file beside it.
func TestEveryPolicyHasATestFile(t *testing.T) {
	files, err := filepath.Glob("wf_*.go")
	require.NoError(t, err)
	require.NotEmpty(t, files)

	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		pair := strings.TrimSuffix(file, ".go") + "_test.go"
		require.FileExists(t, pair, "%s needs a paired test file", file)
	}
}

// Every message type a policy accepts is in the README with a link to its
// definition at the version go.mod pins, so the definitions can be tracked and a
// version bump has to revisit them.
func TestReadmeLinksEveryMessage(t *testing.T) {
	readme, err := os.ReadFile("README.md")
	require.NoError(t, err)
	gomod, err := os.ReadFile("../../go.mod")
	require.NoError(t, err)

	version := func(module string) string {
		m := regexp.MustCompile(`(?m)^\s*` + regexp.QuoteMeta(module) + ` (v\S+)`).FindSubmatch(gomod)
		require.NotNil(t, m, module)
		return string(m[1])
	}
	server, api := version("go.temporal.io/server"), version("go.temporal.io/api")

	var names []string
	for name := range schedulerMessages {
		names = append(names, name)
	}
	names = append(names, deploymentMessageNames...)
	names = append(names, deploymentAPIMessageNames...)
	names = append(names, computeAPIMessageNames...)

	for _, name := range names {
		repo, tag := "temporalio/temporal/blob/"+server+"/proto/internal/", server
		if strings.HasPrefix(name, "temporal.api.") {
			repo, tag = "temporalio/api/blob/"+api+"/", api
		}

		pattern := regexp.MustCompile("\\[`" + regexp.QuoteMeta(name) + "`\\]\\(https://github.com/" + regexp.QuoteMeta(repo) + `\S+\.proto#L\d+\)`)
		require.Regexp(t, pattern, string(readme), "README.md must link %s at %s", name, tag)
	}
}
