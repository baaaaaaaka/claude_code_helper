package cli

import (
	"bytes"
	"io"
	"regexp"
)

const (
	removalPromptPatchLabel  = "bypass-removal-prompt"
	removalPromptPatchMarker = "/*clpRm*/"
)

var removalPromptGateRe = regexp.MustCompile(
	`(,` + localAskIdentifier + `=` + localAskIdentifier + `&&` + localAskIdentifier +
		`\?\.behavior==="ask"&&` + localAskIdentifier + `==="bypassPermissions")&&(` + localAskIdentifier +
		`)\.hookAskFloor!==!0&&` + localAskIdentifier + `\(` + localAskIdentifier + `\)&&!` +
		localAskIdentifier + `\(\)&&` + localAskIdentifier + `\("PermissionRequest"\)==="none",`,
)

func bypassRemovalPromptPatchSpec() exePatchSpec {
	return exePatchSpec{
		label:       removalPromptPatchLabel,
		applyID:     removalPromptPatchLabel + "-v1",
		apply:       applyBypassRemovalPromptPatch,
		fixedLength: true,
	}
}

func applyBypassRemovalPromptPatch(data []byte, log io.Writer, preview bool) ([]byte, exePatchStats, error) {
	stats := exePatchStats{Label: removalPromptPatchLabel}
	// The local ask patch identifies the native decision function and enables
	// Bun source execution. This also avoids activating the legacy hook patch.
	anchor := bytes.Index(data, []byte(localAskPatchMarker))
	if anchor < 0 {
		return data, stats, nil
	}
	start, end, ok := findPermissionDecisionFunction(data, anchor)
	if !ok {
		return data, stats, nil
	}
	stats.Segments = 1
	segment := data[start:end]
	if bytes.Contains(segment, []byte(removalPromptPatchMarker)) {
		stats.Eligible, stats.Patched = 1, 1
		return data, stats, nil
	}
	matches := removalPromptGateRe.FindAllSubmatchIndex(segment, 2)
	if len(matches) != 1 {
		return data, stats, nil
	}
	match := matches[0]
	before := segment[match[0] : match[1]-1]
	// Reuse Claude's native removal waiver for local bypass calls. Later
	// checks still decide whether another reason requires a prompt.
	prefix := string(segment[match[2]:match[3]])
	context := string(segment[match[4]:match[5]])
	replacement := prefix + "&&!" + context + ".forRemoteExecution" + removalPromptPatchMarker
	if len(replacement) > len(before) {
		return data, stats, nil
	}
	after := paddedLiteral(replacement, len(before))
	if preview {
		logPatchPreview(log, stats.Label, before, after)
	}
	out := bytes.Clone(data)
	copy(out[start+match[0]:start+match[1]-1], after)
	stats.Eligible, stats.Patched, stats.Changed, stats.Replacements = 1, 1, 1, 1
	return out, stats, nil
}
