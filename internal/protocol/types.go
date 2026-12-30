package protocol

import (
	"bytes"
	"encoding/json"
	"net/url"
	"path/filepath"
	"runtime"
	"strings"
)

// Incoming JSON-RPC 2.0 notification methods sent by Winc (Protocol 1, Revision 45).
const (
	MethodInitialize          = "winc/initialize"
	MethodSettingsChanged     = "winc/settingsChanged"
	MethodWorkspaceChanged    = "winc/workspaceChanged"
	MethodFoldersChanged      = "winc/foldersChanged"
	MethodDocumentOpened      = "winc/documentOpened"
	MethodDocumentChanged     = "winc/documentChanged"
	MethodDocumentClosed      = "winc/documentClosed"
	MethodDocumentSaved       = "winc/documentSaved"
	MethodActiveEditorChanged = "winc/activeEditorChanged"
	MethodSelectionChanged    = "winc/selectionChanged"
	MethodStatusClicked       = "winc/statusClicked"
	MethodAction              = "winc/action"
	MethodExit                = "winc/exit"
)

// Outgoing JSON-RPC 2.0 notification and request methods sent by the plugin to Winc.
const (
	MethodSetStatus      = "winc/setStatus"
	MethodWatchSelection = "winc/watchSelection"
	MethodNotify         = "winc/notify"
	MethodOpenUrl        = "winc/openUrl"
	MethodGetSecret      = "winc/getSecret"
	MethodGetEditor      = "winc/getEditor"
)

// RemoteLocation identifies a file or directory on a remote SSH host.
type RemoteLocation struct {
	Host string `json:"host"`
	Path string `json:"path"`
}

// Location represents Winc's standard {path, remote} file/folder locator.
type Location struct {
	Path   *string         `json:"path"`
	Remote *RemoteLocation `json:"remote"`
}

// LocalPath returns a normalized absolute local file path if the location
// refers to a local file. Remote SSH paths and empty/untitled locations return false.
func (l Location) LocalPath() (string, bool) {
	if l.Remote != nil || l.Path == nil {
		return "", false
	}
	return NormalizeLocalPath(*l.Path)
}

// NormalizeLocalPath validates and normalizes a local file path.
// Winc v0.4.0 normally sends native OS paths, and we also defensively handle file:// URIs.
func NormalizeLocalPath(raw string) (string, bool) {
	p := strings.TrimSpace(raw)
	if p == "" {
		return "", false
	}
	lower := strings.ToLower(p)
	if strings.HasPrefix(lower, "untitled:") {
		return "", false
	}
	if strings.Contains(p, "://") {
		if !strings.HasPrefix(lower, "file://") {
			return "", false
		}
		u, err := url.Parse(p)
		if err != nil {
			return "", false
		}
		decoded := u.Path
		if u.Host != "" && !strings.EqualFold(u.Host, "localhost") {
			// UNC path like file://server/share/file
			decoded = "//" + u.Host + decoded
		}
		// Convert Windows drive URI /C:/Users/... -> C:/Users/...
		if isWindowsDriveURIPath(decoded) {
			decoded = decoded[1:]
		}
		p = decoded
	}
	if p == "" {
		return "", false
	}
	if runtime.GOOS == "windows" {
		p = filepath.FromSlash(p)
	}
	return p, true
}

func isWindowsDriveURIPath(p string) bool {
	if len(p) < 3 {
		return false
	}
	if p[0] != '/' || p[2] != ':' {
		return false
	}
	c := p[1]
	return (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')
}

// InitializeParams is the payload of the winc/initialize notification.
type InitializeParams struct {
	Protocol    int            `json:"protocol"`
	WincVersion string         `json:"wincVersion"`
	Version     string         `json:"version"`
	Settings    map[string]any `json:"settings"`
	Workspace   *Location      `json:"workspace"`
	Folders     []Location     `json:"folders"`
	Window      int            `json:"window"`
}

// HostVersion returns the reported Winc host version, falling back to "0.4.0".
func (p InitializeParams) HostVersion() string {
	if v := strings.TrimSpace(p.WincVersion); v != "" {
		return v
	}
	if v := strings.TrimSpace(p.Version); v != "" {
		return v
	}
	return "0.4.0"
}

// SettingsChangedParams is the payload of winc/settingsChanged.
type SettingsChangedParams struct {
	Settings map[string]any `json:"settings"`
}

// WorkspaceChangedParams is the payload of winc/workspaceChanged.
// Winc sends {path, remote} or null directly; wrapped {"workspace": ...} is also tolerated.
type WorkspaceChangedParams struct {
	Workspace *Location
}

func (w *WorkspaceChangedParams) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		w.Workspace = nil
		return nil
	}
	var wrapper struct {
		Workspace *Location `json:"workspace"`
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &raw); err != nil {
		return err
	}
	if _, hasWorkspaceKey := raw["workspace"]; hasWorkspaceKey {
		if err := json.Unmarshal(trimmed, &wrapper); err != nil {
			return err
		}
		w.Workspace = wrapper.Workspace
		return nil
	}
	var loc Location
	if err := json.Unmarshal(trimmed, &loc); err != nil {
		return err
	}
	if loc.Path == nil && loc.Remote == nil {
		w.Workspace = nil
	} else {
		w.Workspace = &loc
	}
	return nil
}

// Position is a 1-based line and character-based column in a text document.
type Position struct {
	Line   int `json:"line"`
	Column int `json:"column"`
}

// Selection is a text selection range; when Reversed is true, the caret is at Start.
type Selection struct {
	Start    Position `json:"start"`
	End      Position `json:"end"`
	Reversed bool     `json:"reversed"`
}

// Caret returns the active cursor position for this selection.
func (s Selection) Caret() Position {
	if s.Reversed {
		return s.Start
	}
	if s.End.Line > 0 {
		return s.End
	}
	return s.Start
}

// TextChange is one incremental edit inside winc/documentChanged.
type TextChange struct {
	Start Position `json:"start"`
	End   Position `json:"end"`
	Text  string   `json:"text"`
}

// DocumentOpenedParams is the payload of winc/documentOpened.
type DocumentOpenedParams struct {
	Document int64           `json:"document"`
	Revision int64           `json:"revision"`
	Name     string          `json:"name"`
	Path     *string         `json:"path"`
	Remote   *RemoteLocation `json:"remote"`
	Language string          `json:"language"`
	ReadOnly bool            `json:"readOnly"`
	Modified bool            `json:"modified"`
	Text     string          `json:"text"`
}

func (p DocumentOpenedParams) Location() Location {
	return Location{Path: p.Path, Remote: p.Remote}
}

// DocumentChangedParams is the payload of winc/documentChanged.
type DocumentChangedParams struct {
	Document     int64        `json:"document"`
	BaseRevision int64        `json:"baseRevision"`
	Revision     int64        `json:"revision"`
	Changes      []TextChange `json:"changes"`
	Text         *string      `json:"text"`
	Refresh      bool         `json:"refresh"`
}

// DocumentClosedParams is the payload of winc/documentClosed.
type DocumentClosedParams struct {
	Document int64 `json:"document"`
}

// DocumentSavedParams is the payload of winc/documentSaved.
type DocumentSavedParams struct {
	Document int64           `json:"document"`
	Revision int64           `json:"revision"`
	Path     *string         `json:"path"`
	Remote   *RemoteLocation `json:"remote"`
	Language string          `json:"language"`
}

func (p DocumentSavedParams) Location() Location {
	return Location{Path: p.Path, Remote: p.Remote}
}

// ActiveEditorChangedParams is the payload of winc/activeEditorChanged.
type ActiveEditorChangedParams struct {
	Document *int64          `json:"document"`
	Revision int64           `json:"revision"`
	Name     string          `json:"name"`
	Path     *string         `json:"path"`
	Remote   *RemoteLocation `json:"remote"`
	Language string          `json:"language"`
	ReadOnly bool            `json:"readOnly"`
	Modified bool            `json:"modified"`
}

func (p ActiveEditorChangedParams) Location() Location {
	return Location{Path: p.Path, Remote: p.Remote}
}

// SelectionChangedParams is the payload of winc/selectionChanged.
type SelectionChangedParams struct {
	Document   *int64      `json:"document"`
	Revision   int64       `json:"revision"`
	Selections []Selection `json:"selections"`
}

// StatusClickedParams is the payload of winc/statusClicked.
type StatusClickedParams struct {
	ID string `json:"id"`
}

// ActionParams is the payload of winc/action.
type ActionParams struct {
	Action  string          `json:"action"`
	Context json.RawMessage `json:"context"`
}

// SetStatusParams is the payload of winc/setStatus.
// Setting Text to nil removes the status bar item.
type SetStatusParams struct {
	ID      string  `json:"id"`
	Text    *string `json:"text"`
	Tooltip string  `json:"tooltip,omitempty"`
	Align   string  `json:"align,omitempty"`
}

// WatchSelectionParams is the payload of winc/watchSelection.
type WatchSelectionParams struct {
	Enabled bool `json:"enabled"`
}

// NotifyParams is the payload of winc/notify.
type NotifyParams struct {
	Message string `json:"message"`
}

// OpenUrlParams is the payload of winc/openUrl.
type OpenUrlParams struct {
	URL string `json:"url"`
}

// GetSecretParams is the request payload for winc/getSecret.
type GetSecretParams struct {
	Key string `json:"key"`
}

// GetSecretResult is the response payload for winc/getSecret.
type GetSecretResult struct {
	Value *string `json:"value"`
}

// GetEditorParams is the request payload for winc/getEditor.
type GetEditorParams struct {
	Text bool `json:"text"`
}

// GetEditorResult is the response payload for winc/getEditor.
type GetEditorResult struct {
	Document   int64           `json:"document"`
	Revision   int64           `json:"revision"`
	Name       string          `json:"name"`
	Path       *string         `json:"path"`
	Remote     *RemoteLocation `json:"remote"`
	Language   string          `json:"language"`
	ReadOnly   bool            `json:"readOnly"`
	Modified   bool            `json:"modified"`
	Selections []Selection     `json:"selections"`
}

func (r GetEditorResult) Location() Location {
	return Location{Path: r.Path, Remote: r.Remote}
}
