package main

import (
	"bufio"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"testing"
)

func TestCutRewriteAndHostHeader(t *testing.T) {
	ok, rest := cutRewrite("rewrite:host:192.168.2.1:80")
	if !ok || rest != "host:192.168.2.1:80" {
		t.Fatalf("got %v %q", ok, rest)
	}
	if ok, rest = cutRewrite("host:192.168.2.1:80"); ok || rest != "host:192.168.2.1:80" {
		t.Fatalf("plain target changed: %v %q", ok, rest)
	}
	if h := hostHeader(netip.MustParseAddrPort("192.168.2.1:80")); h != "192.168.2.1" {
		t.Fatalf("port 80 host %q", h)
	}
	if h := hostHeader(netip.MustParseAddrPort("192.168.2.1:8080")); h != "192.168.2.1:8080" {
		t.Fatalf("host %q", h)
	}
}

func TestPipeRewrittenPointsHeadersAtTheDevice(t *testing.T) {
	cl, cr := net.Pipe() // browser side: cl is the browser, cr is the forward's local conn
	dl, dr := net.Pipe() // device side: dl is the forward's remote conn, dr is the device
	go pipeRewritten(cr, dl, "192.168.2.1", "127.0.0.1:8086")
	go func() {
		cl.Write([]byte("GET /css/main.css HTTP/1.1\r\nHost: 127.0.0.1:8086\r\nReferer: http://127.0.0.1:8086/\r\nUser-Agent: test\r\n\r\n"))
	}()
	req, err := http.ReadRequest(bufio.NewReader(dr))
	if err != nil {
		t.Fatal(err)
	}
	if req.Host != "192.168.2.1" || req.Header.Get("Referer") != "http://192.168.2.1/" {
		t.Fatalf("host %q referer %q", req.Host, req.Header.Get("Referer"))
	}
	if req.Header.Get("User-Agent") != "test" {
		t.Fatal("other headers must survive")
	}
	go dr.Write([]byte("HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok"))
	resp, err := http.ReadResponse(bufio.NewReader(cl), nil)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("reply not relayed: %v", err)
	}
	cl.Close()
	dr.Close()
}

func TestRewriteAddsRefererForAssetsOnly(t *testing.T) {
	asset, _ := http.NewRequest("GET", "http://127.0.0.1:8086/js/lib.js", nil)
	rewriteRequest(asset, "192.168.2.1", "127.0.0.1:8086")
	if asset.Header.Get("Referer") != "http://192.168.2.1/" {
		t.Fatalf("asset referer %q", asset.Header.Get("Referer"))
	}
	root, _ := http.NewRequest("GET", "http://127.0.0.1:8086/", nil)
	rewriteRequest(root, "192.168.2.1", "127.0.0.1:8086")
	if strings.TrimSpace(root.Header.Get("Referer")) != "" {
		t.Fatal("first page load must stay as the browser sent it")
	}
}

func TestRewriteKeepsConnectionClose(t *testing.T) {
	cl, cr := net.Pipe()
	dl, dr := net.Pipe()
	go pipeRewritten(cr, dl, "192.168.2.1", "127.0.0.1:8086")
	go func() {
		cl.Write([]byte("GET / HTTP/1.1\r\nHost: 127.0.0.1:8086\r\nConnection: close\r\n\r\n"))
	}()
	req, err := http.ReadRequest(bufio.NewReader(dr))
	if err != nil {
		t.Fatal(err)
	}
	if !req.Close {
		t.Fatal("the client asked for Connection: close but the device was not told")
	}
}
