package main

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
)

// A forward line written "LISTEN=rewrite:TARGET" relays plain HTTP and rewrites, request by request, the headers that
// name this PC's forward so they name the device instead. Some device web servers (the TP-Link VX230) answer 406 to
// anything whose Host or Referer is not their own address, which leaves a page opened through a forward without its
// CSS and scripts. Nothing else in the request or any response is changed. HTTPS cannot be rewritten (the browser
// encrypts those headers), so it is relayed as bytes.

// cutRewrite strips a leading "rewrite:" from a forward target.
func cutRewrite(target string) (bool, string) {
	rest, ok := strings.CutPrefix(strings.TrimSpace(target), "rewrite:")
	if !ok {
		return false, target
	}
	return true, rest
}

// hostHeader is the Host value a browser would use for the device itself.
func hostHeader(to netip.AddrPort) string {
	if to.Port() == 80 {
		return to.Addr().String()
	}
	return to.String()
}

// rewriteRequest points the headers that name this forward at the device. A request with no Referer gets the device's
// own page as its Referer, as the device expects of anything but the first page load.
func rewriteRequest(req *http.Request, deviceHost, listenAddr string) {
	req.Host = deviceHost
	req.Header.Del("Connection")
	for _, k := range []string{"Referer", "Origin"} {
		if v := req.Header.Get(k); v != "" {
			req.Header.Set(k, strings.ReplaceAll(v, listenAddr, deviceHost))
		}
	}
	if req.Header.Get("Referer") == "" && req.URL.Path != "/" && req.URL.Path != "" {
		req.Header.Set("Referer", "http://"+deviceHost+"/")
	}
}

// pipeRewritten relays HTTP requests from local to remote with rewriteRequest applied, and the replies back as bytes.
func pipeRewritten(local, remote net.Conn, deviceHost, listenAddr string) {
	done := make(chan struct{}, 2)
	go func() {
		br := bufio.NewReader(local)
		for {
			req, err := http.ReadRequest(br)
			if err != nil {
				break
			}
			rewriteRequest(req, deviceHost, listenAddr)
			req.Close = false
			if err := req.Write(remote); err != nil {
				break
			}
		}
		done <- struct{}{}
	}()
	go func() { io.Copy(local, remote); done <- struct{}{} }()
	<-done
}
