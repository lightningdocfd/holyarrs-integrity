package main

import (
	"os/exec"
	"strings"
	"testing"

	"github.com/lightningdocfd/holyarrs-integrity/check"
)

func TestPageScript(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	if out, err := exec.Command(node, "testdata/page_test.js", "web/app.js").CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
}

// Browsers may not fetch a plugin page's other files from its restricted frame, so the page must be whole.
func TestPageIsSelfContained(t *testing.T) {
	name := "a __APP__ <x>.mkv"
	s := &scanner{records: map[string]record{"/m/" + name: {Rules: rulesVersion, Result: check.Result{Path: "/m/" + name, Status: check.Bad, Reasons: []string{"</script>"}}}}}
	body := string(s.pageFile("index.html").Body)
	if strings.Contains(body, "src=") || !strings.Contains(body, appJS) {
		t.Fatal("the page does not carry its own script")
	}
	if strings.Count(body, "</script>") != 2 || !strings.Contains(body, `"name":"a __APP__ \u003cx\u003e.mkv"`) {
		t.Fatalf("a file name changed the page: %d", strings.Count(body, "</script>"))
	}
}
