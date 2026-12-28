package workspace

import (
	"encoding/json"
	"fmt"
	"os"
)

type wireFileChange struct {
	Kind        ChangeKind  `json:"kind"`
	Path        string      `json:"path"`
	OldPath     string      `json:"old_path,omitempty"`
	Binary      bool        `json:"binary,omitempty"`
	BeforeKind  FileKind    `json:"before_kind,omitempty"`
	AfterKind   FileKind    `json:"after_kind,omitempty"`
	BeforeMode  os.FileMode `json:"before_mode,omitempty"`
	AfterMode   os.FileMode `json:"after_mode,omitempty"`
	BeforeDig   string      `json:"before_digest,omitempty"`
	AfterDig    string      `json:"after_digest,omitempty"`
	BeforeLink  string      `json:"before_link,omitempty"`
	AfterLink   string      `json:"after_link,omitempty"`
	BeforeBytes []byte      `json:"before_bytes,omitempty"`
	AfterBytes  []byte      `json:"after_bytes,omitempty"`
}

type wirePatchBundle struct {
	Version     int              `json:"version"`
	PatchDigest string           `json:"patch_digest"`
	SavedAt     string           `json:"saved_at"`
	BaselineID  string           `json:"baseline_id"`
	CandidateID string           `json:"candidate_id"`
	Changes     []wireFileChange `json:"changes"`
}

func marshalPatchBundleJSON(ps *PatchSet) []byte {
	w := wirePatchBundle{
		Version: 1, PatchDigest: ps.Digest(), SavedAt: nowUTCString(),
		BaselineID: ps.BaselineID, CandidateID: ps.CandidateID,
	}
	for _, c := range ps.Changes {
		w.Changes = append(w.Changes, wireFileChange{
			Kind: c.Kind, Path: c.Path, OldPath: c.OldPath, Binary: c.Binary,
			BeforeKind: c.BeforeKind, AfterKind: c.AfterKind,
			BeforeMode: c.BeforeMode, AfterMode: c.AfterMode,
			BeforeDig: c.BeforeDig, AfterDig: c.AfterDig,
			BeforeLink: c.BeforeLink, AfterLink: c.AfterLink,
			BeforeBytes: c.BeforeBytes, AfterBytes: c.AfterBytes,
		})
	}
	b, _ := json.MarshalIndent(w, "", "  ")
	return append(b, '\n')
}

// LoadPatchBundle reads a JSON bundle saved by SavePatchBundle.
func LoadPatchBundle(path string) (*PatchSet, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var w wirePatchBundle
	if err := json.Unmarshal(data, &w); err != nil {
		return nil, fmt.Errorf("workspace: parse patch bundle: %w", err)
	}
	ps := &PatchSet{BaselineID: w.BaselineID, CandidateID: w.CandidateID}
	for _, c := range w.Changes {
		ps.Changes = append(ps.Changes, FileChange{
			Kind: c.Kind, Path: c.Path, OldPath: c.OldPath, Binary: c.Binary,
			BeforeKind: c.BeforeKind, AfterKind: c.AfterKind,
			BeforeMode: c.BeforeMode, AfterMode: c.AfterMode,
			BeforeDig: c.BeforeDig, AfterDig: c.AfterDig,
			BeforeLink: c.BeforeLink, AfterLink: c.AfterLink,
			BeforeBytes: c.BeforeBytes, AfterBytes: c.AfterBytes,
		})
	}
	return ps, nil
}
