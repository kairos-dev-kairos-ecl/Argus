// Package mmdbtest writes a miniature GeoLite2 City database, so that tests need no
// download from MaxMind.
package mmdbtest

import (
	"bytes"
	"encoding/binary"
	"math"
	"net/netip"
	"os"
	"path/filepath"
	"sort"
	"testing"
)

// Network is the only one in the database.
const Network = "8.8.8.0/24"

// Write makes a database that places Network in the given city, and returns its path.
// The format is at https://maxmind.github.io/MaxMind-DB/.
func Write(t testing.TB, city string) string {
	t.Helper()
	network := netip.MustParsePrefix(Network)
	address, nodes := network.Addr().As4(), network.Bits()

	// A node for each bit of the network, with a record for 0 and one for 1. The one
	// on the way leads to the next node, and at the end to the data.
	var b bytes.Buffer
	for i := range nodes {
		next := i + 1
		if next == nodes {
			next = nodes + 16 // the data starts 16 bytes after the tree
		}
		records := [2]int{nodes, nodes} // means that nothing is known
		records[address[i/8]>>(7-i%8)&1] = next
		for _, r := range records {
			b.Write([]byte{byte(r >> 16), byte(r >> 8), byte(r)})
		}
	}
	b.Write(make([]byte, 16))
	names := func(name string) map[string]any { return map[string]any{"en": name} }
	encode(&b, map[string]any{
		"city":     map[string]any{"names": names(city)},
		"country":  map[string]any{"iso_code": "US"},
		"location": map[string]any{"latitude": 37.5, "longitude": -122.25},
		"subdivisions": []any{
			map[string]any{"names": names("California")},
		},
	})
	b.WriteString("\xab\xcd\xefMaxMind.com")
	encode(&b, map[string]any{
		"binary_format_major_version": uint16(2),
		"binary_format_minor_version": uint16(0),
		"database_type":               "GeoLite2-City",
		"ip_version":                  uint16(4),
		"node_count":                  uint32(nodes),
		"record_size":                 uint16(24),
	})

	path := filepath.Join(t.TempDir(), "GeoLite2-City.mmdb")
	if err := os.WriteFile(path, b.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func encode(b *bytes.Buffer, value any) {
	// The type is in the first three bits, or in a byte of its own if it is above 7
	control := func(kind, size int) {
		if size > 28 {
			panic("mmdbtest: value too long")
		}
		if kind > 7 {
			b.Write([]byte{byte(size), byte(kind - 7)})
		} else {
			b.WriteByte(byte(kind<<5 | size))
		}
	}
	switch v := value.(type) {
	case string:
		control(2, len(v))
		b.WriteString(v)
	case float64:
		control(3, 8)
		_ = binary.Write(b, binary.BigEndian, math.Float64bits(v))
	case uint16:
		control(5, 2)
		_ = binary.Write(b, binary.BigEndian, v)
	case uint32:
		control(6, 4)
		_ = binary.Write(b, binary.BigEndian, v)
	case map[string]any:
		control(7, len(v))
		keys := make([]string, 0, len(v))
		for key := range v {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			encode(b, key)
			encode(b, v[key])
		}
	case []any:
		control(11, len(v))
		for _, item := range v {
			encode(b, item)
		}
	default:
		panic("mmdbtest: type not supported")
	}
}
