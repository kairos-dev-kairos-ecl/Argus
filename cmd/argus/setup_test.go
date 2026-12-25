package main

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestSetupAddress(t *testing.T) {
	for _, tc := range [][3]string{
		{"https://argus.example.com", "0.0.0.0:8080", "https://argus.example.com/setup"},
		{"", "localhost:8080", "http://localhost:8080/setup"},
		{"", "192.0.2.1:80", "http://192.0.2.1:80/setup"},
		{"", ":8080", "http://localhost:8080/setup"},
		{"", "0.0.0.0:8080", "http://localhost:8080/setup"},
		{"", "[::]:8080", "http://localhost:8080/setup"},
		{"", "[::1]:8080", "http://[::1]:8080/setup"},
	} {
		assert.Equal(t, tc[2], setupAddress(tc[0], tc[1]))
	}
}
