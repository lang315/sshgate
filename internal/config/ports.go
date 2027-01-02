package config

import (
	"fmt"
	"strconv"
	"strings"
)

// PortForward is one port of a Stack: 127.0.0.1:Local here reaches
// 127.0.0.1:Remote on the Dev host. Neither address is a field.
type PortForward struct {
	Local  int `json:"local"`
	Remote int `json:"remote"`
}

func (p PortForward) String() string {
	if p.Local == p.Remote {
		return strconv.Itoa(p.Local)
	}
	return strconv.Itoa(p.Local) + ":" + strconv.Itoa(p.Remote)
}

// ParsePorts reads "PORT" and "LOCAL:REMOTE" entries, at most MaxTunnels. A
// local port below 1024 is refused: macOS and Linux let only root bind one on
// 127.0.0.1.
func ParsePorts(in []string) ([]PortForward, error) {
	if len(in) > MaxTunnels {
		return nil, fmt.Errorf("at most %d ports", MaxTunnels)
	}
	out := make([]PortForward, 0, len(in))
	local := map[int]bool{}
	for _, s := range in {
		l, r, pair := strings.Cut(s, ":")
		if !pair {
			r = l
		}
		p := PortForward{Local: portNumber(l), Remote: portNumber(r)}
		switch {
		case p.Local == 0 || p.Remote == 0:
			return nil, fmt.Errorf("port %q: write \"5432\" or \"8080:80\" (here:server), each 1-65535", s)
		case p.Local < 1024:
			return nil, fmt.Errorf("port %q: a port below 1024 cannot be opened here; map it, for example \"%d:%d\"", s, 8000+p.Local, p.Remote)
		case local[p.Local]:
			return nil, fmt.Errorf("port %d is listed twice", p.Local)
		}
		local[p.Local] = true
		out = append(out, p)
	}
	return out, nil
}

// portNumber is s as a port in plain digits, else 0.
func portNumber(s string) int {
	n, err := strconv.Atoi(s)
	if err != nil || n < 1 || n > 65535 || strconv.Itoa(n) != s {
		return 0
	}
	return n
}
