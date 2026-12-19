package container

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"regexp"
	"strings"

	"davish/internal/apperr"
)

// Info is a container or sandbox the runtime can exec into, as the add
// server dialog offers it.
type Info struct {
	Name   string `json:"name"`
	Image  string `json:"image,omitempty"`
	Status string `json:"status,omitempty"`
}

// List asks the runtime which containers (or sandboxes) are running.
func List(ctx context.Context, k Kind) ([]Info, error) {
	if !k.Valid() {
		return nil, apperr.New(apperr.InvalidInput, "unknown container runtime")
	}
	var args []string
	switch k {
	case KindSandbox:
		args = []string{"sandbox", "ls"}
	case KindSbx:
		args = []string{"ls"}
	default:
		args = []string{"ps", "--format", "{{.Names}}\t{{.Image}}\t{{.Status}}"}
	}
	out, err := local(ctx, k, args...)
	if err != nil {
		return nil, err
	}
	if k == KindDocker || k == "" {
		return parsePS(out), nil
	}
	return parseTable(out), nil
}

// local runs the runtime's program here, for a question about containers
// rather than in one.
func local(ctx context.Context, k Kind, args ...string) (string, error) {
	bin, err := findCLI(k)
	if err != nil {
		return "", err
	}
	c := exec.CommandContext(ctx, bin, args...) //nolint:gosec // the runtime the user chose, fixed arguments
	hide(c)
	var out, errb bytes.Buffer
	c.Stdout, c.Stderr = &out, &limitedBuffer{buf: &errb, max: maxErr}
	if err := c.Run(); err != nil {
		var ae *apperr.Error
		if errors.As(err, &ae) {
			return "", err
		}
		return "", apperr.Wrap(apperr.ConnContainer, "cannot list the containers", &runError{err: err, stderr: clip(errb.String())})
	}
	return out.String(), nil
}

// parsePS reads `docker ps --format` lines: name, image, status.
func parsePS(out string) []Info {
	var list []Info
	for _, line := range strings.Split(out, "\n") {
		f := strings.Split(strings.TrimSpace(line), "\t")
		// A container on several networks may list more than one name.
		name := strings.Split(f[0], ",")[0]
		if !ValidName(name) {
			continue
		}
		in := Info{Name: name}
		if len(f) > 1 {
			in.Image = f[1]
		}
		if len(f) > 2 {
			in.Status = f[2]
		}
		list = append(list, in)
	}
	return list
}

// columnGap separates the columns of a table the CLIs print for people.
var columnGap = regexp.MustCompile(`\S+(?: \S+)*`)

// parseTable reads the table `docker sandbox ls` and `sbx ls` print: a
// header, then a row per sandbox, columns aligned with spaces. The name is
// the column headed NAME or SANDBOX (the first one when neither is there).
func parseTable(out string) []Info {
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	if len(lines) < 2 {
		return nil
	}
	head := columnGap.FindAllStringIndex(lines[0], -1)
	col := func(want ...string) int {
		for i, h := range head {
			title := strings.ToUpper(lines[0][h[0]:h[1]])
			for _, w := range want {
				if title == w {
					return i
				}
			}
		}
		return -1
	}
	nameCol := col("NAME", "SANDBOX", "SANDBOX NAME")
	if nameCol < 0 {
		nameCol = 0
	}
	imageCol, statusCol := col("IMAGE", "TEMPLATE", "AGENT"), col("STATUS", "STATE")
	cell := func(line string, i int) string {
		if i < 0 || i >= len(head) || head[i][0] >= len(line) {
			return ""
		}
		end := len(line)
		if i+1 < len(head) && head[i+1][0] < end {
			end = head[i+1][0]
		}
		return strings.TrimSpace(line[head[i][0]:end])
	}
	var list []Info
	for _, line := range lines[1:] {
		name := cell(line, nameCol)
		if !ValidName(name) {
			continue
		}
		list = append(list, Info{Name: name, Image: cell(line, imageCol), Status: cell(line, statusCol)})
	}
	return list
}
