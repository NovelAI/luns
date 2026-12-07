package tui

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/NovelAI/luns/core/api"
)

// stateVersion is the version of the saved tab file. A file with any other
// version is discarded. Fields added since version 1 are optional.
const stateVersion = 1

type savedState struct {
	Version int        `json:"version"`
	Active  int        `json:"active"`
	Tabs    []savedTab `json:"tabs"`
	// Favorites maps a context to its most recently used namespaces, newest first.
	Favorites map[string][]string `json:"favorites,omitempty"`
	// CommandHistory and FilterHistory hold the prompt histories, oldest first.
	CommandHistory []string `json:"commandHistory,omitempty"`
	FilterHistory  []string `json:"filterHistory,omitempty"`
}

type savedTab struct {
	Context string      `json:"context"`
	Pages   []savedPage `json:"pages"`
}

// savedPage is one table level of a tab's view stack.
type savedPage struct {
	GVR        api.GVR  `json:"gvr"`
	Title      string   `json:"title,omitempty"`
	Crumb      string   `json:"crumb,omitempty"`
	Namespaces []string `json:"namespaces,omitempty"`
	// LabelSelector is the selector of a drill-down; UserSelector is the one set with /-l.
	LabelSelector string `json:"labelSelector,omitempty"`
	UserSelector  string `json:"userSelector,omitempty"`
	FieldSelector string `json:"fieldSelector,omitempty"`
	OwnerUID      string `json:"ownerUID,omitempty"`
	// Search is the filter text as typed, such as "!web".
	Search string `json:"search,omitempty"`
}

// defaultStateDir is $XDG_STATE_HOME/luns, else ~/.local/state/luns, on macOS as well as Linux.
func defaultStateDir() string {
	if d := os.Getenv("XDG_STATE_HOME"); d != "" {
		return filepath.Join(d, "luns")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "state", "luns")
}

// loadState reads the saved tabs. A missing file is not an error. A file that
// cannot be parsed or has an unknown version is removed, and the returned
// message says why.
func loadState(path string) (savedState, string) {
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return savedState{Version: stateVersion}, ""
	}
	var st savedState
	switch {
	case err != nil:
		return savedState{Version: stateVersion}, fmt.Sprintf("saved tabs not readable, starting without them: %v", err)
	case json.Unmarshal(raw, &st) != nil:
		err = json.Unmarshal(raw, &st)
	case st.Version != stateVersion:
		err = fmt.Errorf("unknown version %d", st.Version)
	}
	if err != nil {
		_ = os.Remove(path)
		return savedState{Version: stateVersion}, fmt.Sprintf("saved tabs discarded (%s): %v", path, err)
	}
	return st, ""
}

// saveState writes the tabs through a temporary file and a rename.
func saveState(path string, st savedState) error {
	st.Version = stateVersion
	raw, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
