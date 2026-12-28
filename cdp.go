package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"
)

// Minimal DevTools protocol client.
type CDP struct {
	ws      *wsConn
	wmu     sync.Mutex
	mu      sync.Mutex
	id      int
	pending map[int]chan cdpMsg
	onEvent func(session, method string, params json.RawMessage)
	Closed  chan struct{}
}
type cdpMsg struct {
	ID        int             `json:"id"`
	SessionID string          `json:"sessionId"`
	Method    string          `json:"method"`
	Params    json.RawMessage `json:"params"`
	Result    json.RawMessage `json:"result"`
	Error     *struct {
		Message string `json:"message"`
	} `json:"error"`
}
type M = map[string]any

func dialCDP(url string, onEvent func(string, string, json.RawMessage)) (*CDP, error) {
	ws, err := wsDial(url)
	if err != nil {
		return nil, err
	}
	c := &CDP{ws: ws, pending: map[int]chan cdpMsg{}, onEvent: onEvent, Closed: make(chan struct{})}
	go c.read()
	return c, nil
}

func (c *CDP) read() {
	defer close(c.Closed)
	events := make(chan cdpMsg, 4096)
	defer close(events)
	go func() {
		for m := range events {
			c.onEvent(m.SessionID, m.Method, m.Params)
		}
	}()
	for {
		var m cdpMsg
		if err := c.ws.ReadJSON(&m, c.pong); err != nil {
			return
		}
		if m.ID != 0 {
			c.mu.Lock()
			ch := c.pending[m.ID]
			delete(c.pending, m.ID)
			c.mu.Unlock()
			if ch != nil {
				ch <- m
			}
		} else {
			events <- m
		}
	}
}

func (c *CDP) Call(session, method string, params M, timeout time.Duration, out any) error {
	ch := make(chan cdpMsg, 1)
	c.mu.Lock()
	c.id++
	id := c.id
	c.pending[id] = ch
	c.mu.Unlock()
	defer func() { c.mu.Lock(); delete(c.pending, id); c.mu.Unlock() }()
	msg := M{"id": id, "method": method}
	if params != nil {
		msg["params"] = params
	}
	if session != "" {
		msg["sessionId"] = session
	}
	c.wmu.Lock()
	err := c.ws.WriteJSON(msg)
	c.wmu.Unlock()
	if err != nil {
		return err
	}
	select {
	case m := <-ch:
		if m.Error != nil {
			return errors.New(m.Error.Message)
		}
		if out != nil {
			return json.Unmarshal(m.Result, out)
		}
		return nil
	case <-c.Closed:
		return errors.New("browser closed")
	case <-time.After(timeout):
		return fmt.Errorf("%s timed out", method)
	}
}

// Eval runs JS (promises awaited) as if from a user click and decodes the value.
func (c *CDP) Eval(session, expr string, timeout time.Duration, out any) error {
	var r struct {
		Result struct {
			Value json.RawMessage `json:"value"`
		} `json:"result"`
		ExceptionDetails *struct {
			Text      string `json:"text"`
			Exception struct {
				Description string `json:"description"`
			} `json:"exception"`
		} `json:"exceptionDetails"`
	}
	err := c.Call(session, "Runtime.evaluate", M{"expression": expr, "awaitPromise": true,
		"returnByValue": true, "userGesture": true}, timeout, &r)
	if err != nil {
		return err
	}
	if e := r.ExceptionDetails; e != nil {
		if e.Exception.Description != "" {
			return errors.New(e.Exception.Description)
		}
		return errors.New(e.Text)
	}
	if out != nil && len(r.Result.Value) > 0 {
		return json.Unmarshal(r.Result.Value, out)
	}
	return nil
}

func (c *CDP) pong(p []byte) { c.wmu.Lock(); c.ws.frame(10, p); c.wmu.Unlock() }
