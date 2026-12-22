package awldns

import (
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/miekg/dns"
)

const (
	upstreamTimeout     = 4 * time.Second
	upstreamIdleTimeout = 10 * time.Second
)

// An upstreamClient belongs to a single DNS server and network path.
// Each TCP connection is either in use by one query or idle in the pool.
type upstreamClient struct {
	addr    string
	timeout time.Duration
	ctx     context.Context
	cancel  context.CancelFunc

	mu   sync.Mutex
	idle map[*dns.Conn]*time.Timer
}

func newUpstreamClient(addr string, timeout time.Duration) *upstreamClient {
	ctx, cancel := context.WithCancel(context.Background())
	return &upstreamClient{
		addr:    addr,
		timeout: timeout,
		ctx:     ctx,
		cancel:  cancel,
		idle:    make(map[*dns.Conn]*time.Timer),
	}
}

func (c *upstreamClient) close() {
	c.cancel()
	c.mu.Lock()
	idle := c.idle
	c.idle = nil
	c.mu.Unlock()
	for conn, timer := range idle {
		if timer.Stop() {
			_ = conn.Close()
		}
	}
}

func (c *upstreamClient) exchange(network string, req *dns.Msg) (*dns.Msg, error) {
	// Dialing and any retry share the original deadline.
	ctx, cancel := context.WithTimeout(c.ctx, c.timeout)
	defer cancel()
	client := dns.Client{Net: network, ReadTimeout: c.timeout}

	reuseTCP := network == netTCP && canReuseTCP(req)
	var conn *dns.Conn
	if reuseTCP {
		conn = c.takeTCP()
	}
	if conn != nil {
		resp, err := exchangeOnConn(ctx, &client, req, conn)
		if err == nil {
			c.putTCP(conn)
			return resp, nil
		}
		if ctx.Err() != nil || !brokenConnection(err) {
			return nil, err
		}
		// The server may have closed the connection while it was idle.
	}

	conn, err := client.DialContext(ctx, c.addr)
	if err != nil {
		// The dialer can wrap cancellation in a net.OpError.
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, err
	}
	resp, err := exchangeOnConn(ctx, &client, req, conn)
	if err != nil {
		return nil, err
	}
	if reuseTCP {
		c.putTCP(conn)
	} else {
		_ = conn.Close()
	}
	return resp, nil
}

// exchangeOnConn closes the socket on failure or cancellation. On success
// the caller owns it again and can safely return it to the pool.
func exchangeOnConn(ctx context.Context, client *dns.Client, req *dns.Msg, conn *dns.Conn) (*dns.Msg, error) {
	if err := ctx.Err(); err != nil {
		_ = conn.Close()
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	resp, _, err := client.ExchangeWithConnContext(ctx, req, conn)
	if !stop() {
		return nil, ctx.Err()
	}
	if err == nil && !matchesQuery(req, resp) {
		err = errors.New("upstream DNS response does not match the query")
	}
	if err != nil {
		_ = conn.Close()
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, err
	}
	return resp, nil
}

// ExchangeWithConnContext already checks the ID. Match the question too
// (RFC 5452 section 9.1 and RFC 7766 section 7).
func matchesQuery(req, resp *dns.Msg) bool {
	if !resp.Response || resp.Opcode != req.Opcode {
		return false
	}
	if len(resp.Question) == 0 && len(resp.Answer) == 0 {
		// Some servers omit the question when reporting an error.
		return resp.Rcode == dns.RcodeFormatError || resp.Rcode == dns.RcodeServerFailure ||
			resp.Rcode == dns.RcodeNotImplemented || resp.Rcode == dns.RcodeRefused
	}
	if len(resp.Question) != 1 {
		return false
	}
	want, got := req.Question[0], resp.Question[0]
	return got.Qtype == want.Qtype && got.Qclass == want.Qclass && strings.EqualFold(got.Name, want.Name)
}

func canReuseTCP(req *dns.Msg) bool {
	if req.Opcode != dns.OpcodeQuery {
		return false
	}
	// Zone transfers can span multiple messages. Keep key negotiation separate too.
	switch req.Question[0].Qtype {
	case dns.TypeAXFR, dns.TypeIXFR, dns.TypeTKEY:
		return false
	default:
		return true
	}
}

func brokenConnection(err error) bool {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	// TCP resets and broken pipes have different system errors on Windows.
	op, ok := errors.AsType[*net.OpError](err)
	return ok && !op.Timeout() && (op.Op == "read" || op.Op == "write")
}

func (c *upstreamClient) takeTCP() *dns.Conn {
	c.mu.Lock()
	defer c.mu.Unlock()
	for conn, timer := range c.idle {
		delete(c.idle, conn)
		// Once the timer fires, its callback owns the socket.
		if timer.Stop() {
			return conn
		}
	}
	return nil
}

func (c *upstreamClient) putTCP(conn *dns.Conn) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.idle == nil {
		_ = conn.Close()
		return
	}
	c.idle[conn] = time.AfterFunc(upstreamIdleTimeout, func() {
		c.mu.Lock()
		delete(c.idle, conn)
		c.mu.Unlock()
		_ = conn.Close()
	})
}
