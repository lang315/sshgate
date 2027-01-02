package config

import (
	"slices"
	"strings"
	"testing"
)

func TestParsePorts(t *testing.T) {
	got, err := ParsePorts([]string{"5432", "8080:80"})
	if err != nil || !slices.Equal(got, []PortForward{{5432, 5432}, {8080, 80}}) {
		t.Fatalf("%v %v", got, err)
	}
	if s := got[0].String() + " " + got[1].String(); s != "5432 8080:80" {
		t.Fatal(s)
	}
	for _, c := range []struct {
		in   []string
		want string
	}{
		{[]string{"80"}, `"8080:80"`}, // the hint names a mapping that works
		{[]string{"443:8443"}, "below 1024"},
		{[]string{"5432", "5432:5433"}, "listed twice"},
		{[]string{""}, "write"}, {[]string{"0"}, "write"}, {[]string{"65536"}, "write"}, {[]string{"+5432"}, "write"},
		{[]string{"5432:"}, "write"}, {[]string{"1:2:3"}, "write"}, {[]string{"127.0.0.1:5432"}, "write"}, {[]string{"0.0.0.0:5432:5432"}, "write"},
		{slices.Repeat([]string{"5432"}, 33), "at most 32"},
	} {
		if _, err := ParsePorts(c.in); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%q: %v", c.in, err)
		}
	}
}
