package netx

import (
	"reflect"
	"strings"
	"testing"
)

func TestParseNameservers(t *testing.T) {
	input := `
# Termux resolv.conf
nameserver 8.8.8.8
nameserver 8.8.4.4 ; fallback
nameserver 2001:4860:4860::8888
nameserver 8.8.8.8 # duplicate
nameserver not-an-ip
search localdomain
`
	got := ParseNameservers(strings.NewReader(input))
	want := []string{
		"8.8.8.8:53",
		"8.8.4.4:53",
		"[2001:4860:4860::8888]:53",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ParseNameservers() = %v, want %v", got, want)
	}
}
