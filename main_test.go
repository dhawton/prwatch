package main

import (
	"io"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestPageCarriesUIVersion(t *testing.T) {
	ui := uiVersion(page)
	if len(ui) != 12 {
		t.Fatalf("uiVersion = %q, want 12 hex chars", ui)
	}
	srv := httptest.NewServer(handler(NewPoller(nil, 0), nil))
	defer srv.Close()
	res, err := srv.Client().Get(srv.URL + "/?v=old")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if strings.Contains(string(body), "__UI_VERSION__") || !strings.Contains(string(body), `const UI = "`+ui+`"`) {
		t.Errorf("page does not carry ui version %s", ui)
	}
}
