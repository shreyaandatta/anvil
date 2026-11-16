package events

import (
	"encoding/json"
	"errors"
	"net"
	"os"
	"sync"
)

// Server fans the bus out to every connected client as newline-delimited JSON.
//
// Watch it with:
//
//	nc -U /tmp/anvil.sock
//
// Each client gets its own bounded queue. A slow client drops its own events;
// it cannot slow down other clients, and it can never slow down the bus, which
// in turn can never slow down the engine.
type Server struct {
	ln  net.Listener
	bus *Bus

	mu      sync.Mutex
	clients map[*client]struct{}

	done chan struct{}
	wg   sync.WaitGroup
}

type client struct {
	conn net.Conn
	q    chan Event
}

const clientQueue = 1024

// ListenUnix starts serving bus on a Unix socket at path. A stale socket file
// left by a previous run is removed first.
func ListenUnix(path string, bus *Bus) (*Server, error) {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	return Serve(ln, bus), nil
}

// Serve starts serving bus on an existing listener.
func Serve(ln net.Listener, bus *Bus) *Server {
	s := &Server{
		ln:      ln,
		bus:     bus,
		clients: map[*client]struct{}{},
		done:    make(chan struct{}),
	}
	s.wg.Add(2)
	go s.accept()
	go s.pump()
	return s
}

// Addr returns the listener's address.
func (s *Server) Addr() net.Addr { return s.ln.Addr() }

func (s *Server) accept() {
	defer s.wg.Done()
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return // listener closed
		}
		c := &client{conn: conn, q: make(chan Event, clientQueue)}
		s.mu.Lock()
		s.clients[c] = struct{}{}
		s.mu.Unlock()

		s.wg.Add(1)
		go s.write(c)
	}
}

// pump moves events from the bus to every client queue without ever blocking.
func (s *Server) pump() {
	defer s.wg.Done()
	for {
		select {
		case <-s.done:
			return
		case e := <-s.bus.C():
			s.mu.Lock()
			for c := range s.clients {
				select {
				case c.q <- e:
				default: // this client is behind; it loses this event
				}
			}
			s.mu.Unlock()
		}
	}
}

func (s *Server) write(c *client) {
	defer s.wg.Done()
	defer func() {
		s.mu.Lock()
		delete(s.clients, c)
		s.mu.Unlock()
		c.conn.Close()
	}()
	enc := json.NewEncoder(c.conn) // Encode appends the newline
	for {
		select {
		case <-s.done:
			return
		case e := <-c.q:
			if err := enc.Encode(e); err != nil {
				return // client went away
			}
		}
	}
}

// Close stops the server and disconnects every client.
func (s *Server) Close() error {
	select {
	case <-s.done:
		return nil
	default:
	}
	close(s.done)
	err := s.ln.Close()
	s.mu.Lock()
	for c := range s.clients {
		c.conn.Close()
	}
	s.mu.Unlock()
	s.wg.Wait()
	return err
}
