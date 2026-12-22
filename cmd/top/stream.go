package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strconv"
	"time"

	tea "charm.land/bubbletea/v2"
	qsv1 "github.com/omalloc/tavern/api/defined/v1/qs"
)

type Graph = qsv1.Graph

type disconnectedMsg struct{ err error }

type sourceMsg struct {
	ctx   context.Context
	local bool
}

func subscription(req *http.Request, send func(tea.Msg)) func(int) {
	var limit int
	var cancel context.CancelFunc
	// Only match cache paths against local disks when the SSE peer is local.
	trace := &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) {
		src, _ := info.Conn.LocalAddr().(*net.TCPAddr)
		dst, _ := info.Conn.RemoteAddr().(*net.TCPAddr)
		local := dst != nil && (dst.IP.IsLoopback() || src != nil && src.IP.Equal(dst.IP))
		send(sourceMsg{ctx: req.Context(), local: local})
	}}
	return func(rows int) {
		if rows <= limit {
			return
		}
		if cancel != nil {
			cancel()
		}
		// Keep a second page for scrolling without reconnecting on every resize.
		limit = max(10, rows*2)
		ctx, stop := context.WithCancel(req.Context())
		cancel = stop
		r := req.Clone(httptrace.WithClientTrace(ctx, trace))
		query := r.URL.Query()
		query.Set("hot_limit", strconv.Itoa(limit))
		r.URL.RawQuery = query.Encode()
		go watch(r, send)
	}
}

func watch(req *http.Request, send func(tea.Msg)) {
	client := &http.Client{Transport: &http.Transport{ResponseHeaderTimeout: 10 * time.Second}}
	defer client.CloseIdleConnections()
	ctx := req.Context()
	for ctx.Err() == nil {
		err := stream(client, req, send)
		if ctx.Err() != nil {
			return
		}
		send(disconnectedMsg{err})
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
}

func stream(client *http.Client, req *http.Request, send func(tea.Msg)) error {
	resp, err := client.Do(req)
	if err != nil {
		// Avoid printing credentials or query parameters from the endpoint.
		if e, ok := err.(*url.Error); ok {
			return e.Err
		}
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %s", resp.Status)
	}

	// QS sends one JSON line per event, potentially spanning many buckets.
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(nil, 4<<20)
	for scanner.Scan() {
		data, ok := bytes.CutPrefix(scanner.Bytes(), []byte("data:"))
		if !ok {
			continue
		}
		var graph Graph
		if json.Unmarshal(data, &graph) == nil && graph.Data != nil {
			send(&graph)
		}
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	return io.EOF
}
