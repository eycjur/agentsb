package sandbox

import (
	"reflect"
	"testing"
)

func TestParseList(t *testing.T) {
	// sbx ls --json の実出力（抜粋）。
	data := []byte(`[
  {
    "name": "agentsb-agentsb",
    "id": "37407a11-5b47-412f-8fc0-da8814f47473",
    "agent": "shell",
    "status": "running",
    "last_used_at": "2026-11-25T15:20:06.97502Z",
    "mounts": ["/work/agentsb:/work/agentsb"],
    "workspaces": ["/work/agentsb"],
    "created_at": "2026-11-10T13:20:06Z"
  },
  {
    "name": "agentsb-helpful-tools",
    "status": "stopped",
    "workspaces": ["/work/helpful tools"]
  }
]`)
	got, err := parseList(data)
	if err != nil {
		t.Fatal(err)
	}
	want := []Info{
		{Name: "agentsb-agentsb", Status: "running", Workspaces: []string{"/work/agentsb"}},
		{Name: "agentsb-helpful-tools", Status: "stopped", Workspaces: []string{"/work/helpful tools"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}
