package xcode

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"time"
)

// maxDistributionLog bounds the distribution log ExportNeverUploaded reads; real ones are
// under 10 MB. A longer one proves nothing.
const maxDistributionLog = 64 << 20

var (
	bundleRE = regexp.MustCompile(`Created bundle at path "(/[^"\n]+\.xcdistributionlogs)"`)
	// stepRE finds the step that ended the export, in IDEDistribution.verbose.log.
	stepRE   = regexp.MustCompile(`(?m)^\d{4}-\d\d-\d\d \d\d:\d\d:\d\d [+-]\d{4} .*?Step failed: <(\w+):`)
	stampRE  = regexp.MustCompile(`(?m)^\d{4}-\d\d-\d\d \d\d:\d\d:\d\d [+-]\d{4} `)
	domainRE = regexp.MustCompile(`Error Domain=(.+?) Code=`)

	// uploadSigns appear, on the console or in the distribution log, once an upload has begun.
	uploadSigns = [][]byte{[]byte("Starting upload"), []byte("Uploading "), []byte("uploadEvent='<")}
	// networkSigns mean a connection failed; the same export may work later, whatever step it hit.
	networkSigns = [][]byte{[]byte("NSURLErrorDomain"), []byte("kCFErrorDomainCFNetwork"), []byte("NSPOSIXErrorDomain")}

	// localSteps run before the upload step and use only files on this Mac.
	localSteps = []string{"IDEDistributionAnalyzeArchiveStep", "IDEDistributionPackagingStep"}
	// signingRE matches the errors of the signing step that are about certificates and profiles.
	// The step also talks to Apple, so any other error there may be passing trouble.
	signingRE = regexp.MustCompile(`^(IDEProfileLocatorErrorDomain|IDECodesignResolverErrorDomain|IDEFoundation\..*\.Missing(Feature|Entitlement)Error)$`)
)

// ExportNeverUploaded reports whether console, the output of one failed Export exactly as printed
// (redaction rewrites paths), and the
// distribution log it names prove that xcodebuild gave up before its upload step, for a reason
// another try won't change. That takes positive evidence: xcodebuild itself reported the failure,
// its log names the step that failed, that step comes before the upload, and neither place shows
// an upload. The log must have been written since started, when that Export began. False means
// "not proven": the build may be at Apple (docs/design.md §5.5).
func ExportNeverUploaded(console []byte, started time.Time) bool {
	bundles := bundleRE.FindAllSubmatch(console, -1)
	if len(bundles) != 1 || !bytes.Contains(console, []byte("** EXPORT FAILED **")) || containsAny(console, uploadSigns) {
		return false
	}
	path := filepath.Join(string(bundles[0][1]), "IDEDistribution.verbose.log")
	if fi, err := os.Stat(path); err != nil || !fi.Mode().IsRegular() || fi.Size() > maxDistributionLog ||
		fi.ModTime().Before(started.Truncate(time.Second)) {
		return false
	}
	log, err := os.ReadFile(path)
	if err != nil || containsAny(log, uploadSigns) || containsAny(log, networkSigns) {
		return false
	}
	steps := stepRE.FindAllSubmatchIndex(log, -1)
	if len(steps) != 1 {
		return false
	}
	step := string(log[steps[0][2]:steps[0][3]])
	if slices.Contains(localSteps, step) {
		return true
	}
	if step != "IDEDistributionSigningAssetsStep" {
		return false
	}
	// The step's own error comes first, then the ones that caused it, up to the next entry.
	entry := log[steps[0][3]:]
	if next := stampRE.FindIndex(entry); next != nil {
		entry = entry[:next[0]]
	}
	errs := domainRE.FindAllSubmatch(entry, -1)
	if len(errs) < 2 {
		return false
	}
	for _, e := range errs[1:] {
		if !signingRE.Match(e[1]) {
			return false
		}
	}
	return true
}

func containsAny(b []byte, signs [][]byte) bool {
	return slices.ContainsFunc(signs, func(s []byte) bool { return bytes.Contains(b, s) })
}
