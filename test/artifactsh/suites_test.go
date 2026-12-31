package artifactsh

// Venom runs a script step with /bin/sh unless its first line names another
// shell. On EL that is bash, on Debian and Ubuntu (the CI runners) dash, which
// has no pipefail: a script that sets it passes on one and fails on the other.

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// scriptStep matches a block script step and its first line.
var scriptStep = regexp.MustCompile(`(?m)^[ -]*script: \|\n[ ]*(.*)$`)

var _ = Describe("Venom scripts that set pipefail", func() {
	It("name bash as their shell", func() {
		repo, err := filepath.Abs("../..")
		Expect(err).NotTo(HaveOccurred())
		list, err := exec.Command("git", "-C", repo, "ls-files", "-z", "--", "test/*.yml").Output()
		Expect(err).NotTo(HaveOccurred())

		var bad []string
		bash := 0
		for _, name := range strings.Split(strings.TrimRight(string(list), "\x00"), "\x00") {
			data, err := os.ReadFile(filepath.Join(repo, name))
			if os.IsNotExist(err) {
				continue // deleted in the work tree, the deletion not yet staged
			}
			Expect(err).NotTo(HaveOccurred())
			for _, m := range scriptStep.FindAllStringSubmatchIndex(string(data), -1) {
				first := string(data[m[2]:m[3]])
				switch {
				case first == "#!/bin/bash":
					bash++
				case strings.Contains(first, "pipefail"):
					bad = append(bad, fmt.Sprintf("%s:%d", name, 1+strings.Count(string(data[:m[2]]), "\n")))
				}
			}
		}
		Expect(bad).To(BeEmpty(), "add #!/bin/bash as the first line")
		// Guards the search itself.
		Expect(bash).NotTo(BeZero(), "found no script that names bash")
	})
})
