package main

import (
	"reflect"
	"testing"
)

func TestParseCPUs(t *testing.T) {
	got, err := parseCPUs("0-2,8,96-97\n")
	if want := []int{0, 1, 2, 8, 96, 97}; err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, %v; want %v", got, err, want)
	}
	if _, err := parseCPUs("x"); err == nil {
		t.Error("no error for a bad list")
	}
}
