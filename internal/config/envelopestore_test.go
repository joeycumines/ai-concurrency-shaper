package config

import (
	"strings"
	"testing"
)

func TestReferenceStoreRejectsInvalidOptions(t *testing.T) {
	for _, settings := range []envelopeSettings{
		{StoreTimeout: -1}, {StoreTTL: -1},
		{Store: "redis://host:0"}, {Store: "redis://host:65536"}, {Store: "redis://host:"},
		{Store: "redis://host//2"}, {Store: "redis://host/1/"}, {Store: "redis://host/#"},
		{Store: "redis://user:SECRET@host"}, {Store: "redis://host/SECRET"}, {Store: "invalid://host?password=SECRET"},
	} {
		if err := settings.validateStore(); err == nil || strings.Contains(err.Error(), "SECRET") {
			t.Errorf("expected safe rejection for %+v, got %v", settings, err)
		}
	}
}

func TestRedisStoreIPv6Address(t *testing.T) {
	addr, db, secure, err := parseRedisStoreURL("rediss://[::1]/3")
	if err != nil || addr != "[::1]:6379" || db != 3 || !secure {
		t.Fatalf("%q %d %v %v", addr, db, secure, err)
	}
}
