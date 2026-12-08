package source

import (
	"testing"

	"github.com/piotrkowalczuk/zordon/internal/zgit"
)

func TestNewPrimary_dirWinsOverGit(t *testing.T) {
	dir := t.TempDir()
	p, err := NewPrimary("", mustRepo(t, "github.com/a/x"), dir, zgit.Ref{}, zgit.Sparse{})
	if err != nil {
		t.Fatal(err)
	}
	if p.Kind() != KindDir || p.Dir().String() != dir {
		t.Fatalf("got %+v, want the dir primary at %s", p, dir)
	}
}
