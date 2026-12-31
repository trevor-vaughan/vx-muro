package artifactsh

// Every digest-pinned image reference in the repository names its tag, so that
// copies of one image and tag can be found and compared: a pin bumped in one
// file and not another fails here (docs/maintainer/release.md, "Updating
// pins"). Go test files are left out: their digests are fixtures.

import (
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// pinnedImage matches registry/path[:tag]@sha256:digest.
var pinnedImage = regexp.MustCompile(`([a-z0-9.-]+(?::[0-9]+)?(?:/[a-z0-9._-]+)+)(:\w[\w.-]*)?@sha256:([0-9a-f]{64})`)

var _ = Describe("pinned image digests", func() {
	It("name a tag and agree wherever one image and tag is pinned", func() {
		repo, err := filepath.Abs("../..")
		Expect(err).NotTo(HaveOccurred())
		list, err := exec.Command("git", "-C", repo, "ls-files", "-z", "--cached", "--others", "--exclude-standard").Output()
		Expect(err).NotTo(HaveOccurred())

		var untagged []string
		pins := map[string]map[string][]string{} // image:tag -> digest -> files
		for _, name := range strings.Split(strings.TrimRight(string(list), "\x00"), "\x00") {
			if strings.HasSuffix(name, "_test.go") {
				continue
			}
			info, err := os.Lstat(filepath.Join(repo, name))
			if os.IsNotExist(err) {
				continue // deleted in the work tree, the deletion not yet staged
			}
			Expect(err).NotTo(HaveOccurred())
			if !info.Mode().IsRegular() {
				continue
			}
			data, err := os.ReadFile(filepath.Join(repo, name))
			Expect(err).NotTo(HaveOccurred())
			for _, m := range pinnedImage.FindAllStringSubmatch(string(data), -1) {
				image, tag, digest := strings.Replace(m[1], "docker.io/library/", "docker.io/", 1), m[2], m[3]
				if tag == "" {
					untagged = append(untagged, name+": "+image)
					continue
				}
				if pins[image+tag] == nil {
					pins[image+tag] = map[string][]string{}
				}
				if !slices.Contains(pins[image+tag][digest], name) {
					pins[image+tag][digest] = append(pins[image+tag][digest], name)
				}
			}
		}

		Expect(untagged).To(BeEmpty(), "pinned by digest without a tag")
		repeated := 0
		for ref, digests := range pins {
			Expect(digests).To(HaveLen(1), "%s is pinned to different digests: %v", ref, digests)
			for _, files := range digests {
				if len(files) > 1 {
					repeated++
				}
			}
		}
		// Guards the search itself: the CentOS base is pinned in several files.
		Expect(repeated).NotTo(BeZero(), "found no digest repeated across files")
	})
})

// The integration images pin the OpenVox packages and the release RPM's
// checksum by hand, each in several files: a bump of one copy alone would run
// parity on mismatched versions.
var _ = Describe("OpenVox pins in the integration images", func() {
	It("agree across the Containerfiles", func() {
		files, err := filepath.Glob("../integration/Containerfile.*")
		Expect(err).NotTo(HaveOccurred())
		openvoxPackage := regexp.MustCompile(`\b(openvox[a-z-]*)-([0-9][0-9.]*-[0-9]+\.el[0-9]+)\b`)
		rpmChecksum := regexp.MustCompile(`\b([0-9a-f]{64})  /tmp/openvox-release\.rpm`)
		versions := map[string]map[string][]string{} // package -> version -> files
		checksums := map[string][]string{}           // release RPM checksum -> files
		for _, name := range files {
			data, err := os.ReadFile(name)
			Expect(err).NotTo(HaveOccurred())
			for _, m := range openvoxPackage.FindAllStringSubmatch(string(data), -1) {
				if versions[m[1]] == nil {
					versions[m[1]] = map[string][]string{}
				}
				versions[m[1]][m[2]] = append(versions[m[1]][m[2]], name)
			}
			sum := rpmChecksum.FindStringSubmatch(string(data))
			Expect(sum).NotTo(BeNil(), "%s does not check the release RPM", name)
			checksums[sum[1]] = append(checksums[sum[1]], name)
		}

		Expect(checksums).To(HaveLen(1), "release RPM checksums differ: %v", checksums)
		for pkg, pinned := range versions {
			Expect(pinned).To(HaveLen(1), "%s is pinned to different versions: %v", pkg, pinned)
		}
		// The terminus is released with OpenVoxDB, under its version.
		Expect(versions).To(HaveKey("openvoxdb"))
		Expect(versions).To(HaveKey("openvoxdb-termini"))
		Expect(slices.Collect(maps.Keys(versions["openvoxdb-termini"]))).To(
			Equal(slices.Collect(maps.Keys(versions["openvoxdb"]))), "openvoxdb-termini vs openvoxdb")
		// Guards the search itself: every image installs the agent.
		Expect(versions).To(HaveKey("openvox-agent"))
		for _, at := range versions["openvox-agent"] {
			Expect(at).To(HaveLen(len(files)), "openvox-agent pins found")
		}
	})
})
