// Copyright 2009 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// The nntp package implements a client for the news protocol NNTP,
// as defined in RFC 3977.
package nntp

import (
	"bufio"
	"bytes"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/textproto"
	"sort"
	"strconv"
	"strings"
	"time"
)

// timeFormatNew is the NNTP time format string for NEWNEWS / NEWGROUPS
const timeFormatNew = "20060102 150405"

// timeFormatDate is the NNTP time format string for responses to the DATE command
const timeFormatDate = "20060102150405"

// An Error represents an error response from an NNTP server.
type Error struct {
	Code uint
	Msg  string
}

// A ProtocolError represents responses from an NNTP server
// that seem incorrect for NNTP.
type ProtocolError string

// A Conn represents a connection to an NNTP server. The connection with
// an NNTP server is stateful; it keeps track of what group you have
// selected, if any, and (if you have a group selected) which article is
// current, next, or previous.
//
// Some methods that return information about a specific message take
// either a message-id, which is global across all NNTP servers, groups,
// and messages, or a message-number, which is an integer number that is
// local to the NNTP session and currently selected group.
//
// For all methods that return an io.Reader (or an *Article, which contains
// an io.Reader), that io.Reader is only valid until the next call to a
// method of Conn.
type Conn struct {
	conn    io.WriteCloser
	netConn net.Conn // underlying net.Conn for deadline support
	r       *bufio.Reader
	br      *bodyReader
	close   bool
	// overCmd remembers which overview verb this server answers, so the
	// fallback below is paid once per connection instead of once per batch.
	// "" until the first Overview call decides.
	overCmd string
}

// SetDeadline sets a read/write deadline on the underlying connection.
func (c *Conn) SetDeadline(t time.Time) error {
	if c.netConn != nil {
		return c.netConn.SetDeadline(t)
	}
	return nil
}

// ClearDeadline removes any deadline on the underlying connection.
func (c *Conn) ClearDeadline() {
	if c.netConn != nil {
		c.netConn.SetDeadline(time.Time{})
	}
}

// A Group gives information about a single news group on the server.
type Group struct {
	Name string
	// High and low message-numbers
	High, Low int
	// Status indicates if general posting is allowed --
	// typical values are "y", "n", or "m".
	Status string
}

// An Article represents an NNTP article.
type Article struct {
	Header map[string][]string
	Body   io.Reader
}

// A bodyReader satisfies reads by reading from the connection
// until it finds a line containing just .
type bodyReader struct {
	c   *Conn
	eof bool
	buf *bytes.Buffer
}

var dotnl = []byte(".\n")
var dotdot = []byte("..")

func (r *bodyReader) Read(p []byte) (n int, err error) {
	if r.eof {
		return 0, io.EOF
	}
	if r.buf == nil {
		r.buf = &bytes.Buffer{}
	}
	if r.buf.Len() == 0 {
		b, err := r.c.r.ReadBytes('\n')
		if err != nil {
			return 0, err
		}
		// canonicalize newlines
		if b[len(b)-2] == '\r' { // crlf->lf
			b = b[0 : len(b)-1]
			b[len(b)-1] = '\n'
		}
		// stop on .
		if bytes.Equal(b, dotnl) {
			r.eof = true
			return 0, io.EOF
		}
		// unescape leading ..
		if bytes.HasPrefix(b, dotdot) {
			b = b[1:]
		}
		r.buf.Write(b)
	}
	n, _ = r.buf.Read(p)
	return
}

func (r *bodyReader) discard() error {
	_, err := io.ReadAll(r)
	return err
}

// articleReader satisfies reads by dumping out an article's headers
// and body.
type articleReader struct {
	a          *Article
	headerdone bool
	headerbuf  *bytes.Buffer
}

func (r *articleReader) Read(p []byte) (n int, err error) {
	if r.headerbuf == nil {
		buf := new(bytes.Buffer)
		for k, fv := range r.a.Header {
			for _, v := range fv {
				fmt.Fprintf(buf, "%s: %s\n", k, v)
			}
		}
		if r.a.Body != nil {
			fmt.Fprintf(buf, "\n")
		}
		r.headerbuf = buf
	}
	if !r.headerdone {
		n, err = r.headerbuf.Read(p)
		if err == io.EOF {
			err = nil
			r.headerdone = true
		}
		if n > 0 {
			return
		}
	}
	if r.a.Body != nil {
		n, err = r.a.Body.Read(p)
		if err == io.EOF {
			r.a.Body = nil
		}
		return
	}
	return 0, io.EOF
}

func (a *Article) String() string {
	id, ok := a.Header["Message-Id"]
	if !ok {
		return "[NNTP article]"
	}
	return fmt.Sprintf("[NNTP article %s]", id[0])
}

func (a *Article) WriteTo(w io.Writer) (int64, error) {
	return io.Copy(w, &articleReader{a: a})
}

func (p ProtocolError) Error() string {
	return string(p)
}

func (e Error) Error() string {
	return fmt.Sprintf("%03d %s", e.Code, e.Msg)
}

func maybeId(cmd, id string) string {
	if len(id) > 0 {
		return cmd + " " + id
	}
	return cmd
}

func newConn(c net.Conn) (res *Conn, err error) {
	res, _, err = newConnGreeting(c)
	return
}

// newConnGreeting builds the Conn and hands back the server's greeting line so
// the caller can inspect it. This matters for pooling: a server that is at the
// account's concurrent-connection limit accepts the TCP connection and then
// says so in the greeting (502), so a dial that ignores the greeting looks
// successful and only fails on the first real command.
func newConnGreeting(c net.Conn) (*Conn, string, error) {
	res := &Conn{
		conn:    c,
		netConn: c,
		r:       bufio.NewReaderSize(c, 1<<20),
	}
	line, err := res.r.ReadString('\n')
	if err != nil {
		return nil, "", err
	}
	return res, strings.TrimRight(line, "\r\n"), nil
}

// Dial connects to an NNTP server.
// The network and addr are passed to net.Dial to
// make the connection.
//
// Example:
//
//	conn, err := nntp.Dial("tcp", "my.news:nntp")
func Dial(network, addr string) (*Conn, error) {
	c, err := net.Dial(network, addr)
	if err != nil {
		return nil, err
	}
	return newConn(c)
}

// Same as Dial but handles TLS connections
func DialTLS(network, addr string, config *tls.Config) (*Conn, error) {
	// dial
	c, err := tls.Dial(network, addr, config)
	if err != nil {
		return nil, err
	}
	// return nntp Conn
	return newConn(c)
}

func (c *Conn) body() io.Reader {
	c.br = &bodyReader{c: c}
	return c.br
}

// maxResponseLine bounds one multiline-response line. The longest legitimate
// line in any of these responses is an overview row a few KB long; a line
// growing past a megabyte means the stream has desynced (or the server is
// hostile), and the old unbounded ReadString would grow a buffer without
// limit while waiting for a newline that may never come.
const maxResponseLine = 1 << 20

// readStrings reads a list of strings from the NNTP connection,
// stopping at a line containing only a . (Convenience method for
// LIST, etc.) Each line is bounded by maxResponseLine.
func (c *Conn) readStrings() ([]string, error) {
	var sv []string
	var acc []byte
	for {
		frag, err := c.r.ReadSlice('\n')
		acc = append(acc, frag...)
		if err == bufio.ErrBufferFull {
			if len(acc) > maxResponseLine {
				return nil, ProtocolError("response line exceeds 1MB — stream desync")
			}
			continue
		}
		if err != nil {
			return nil, err
		}
		line := string(acc)
		acc = acc[:0]
		if strings.HasSuffix(line, "\r\n") {
			line = line[0 : len(line)-2]
		} else if strings.HasSuffix(line, "\n") {
			line = line[0 : len(line)-1]
		}
		if line == "." {
			break
		}
		sv = append(sv, line)
	}
	return sv, nil
}

// Authenticate logs in to the NNTP server.
// It only sends the password if the server requires one.
func (c *Conn) Authenticate(username, password string) error {
	code, _, err := c.cmd(2, "AUTHINFO USER %s", username)
	if code/100 == 3 {
		_, _, err = c.cmd(2, "AUTHINFO PASS %s", password)
	}
	return err
}

// cmd executes an NNTP command:
// It sends the command given by the format and arguments, and then
// reads the response line. If expectCode > 0, the status code on the
// response line must match it. 1 digit expectCodes only check the first
// digit of the status code, etc.
func (c *Conn) cmd(expectCode uint, format string, args ...interface{}) (code uint, line string, err error) {
	return c.cmdLine(expectCode, fmt.Sprintf(format, args...))
}

// cmdLine is cmd for an ALREADY-COMPOSED command line — the callers that build
// "STAT <msgid>" with maybeId, where the id is arbitrary poster-chosen bytes.
// Those lines used to go through cmd and be treated as the printf FORMAT: a
// legal '%' in a message-id became "%!o(MISSING)" on the wire, every STAT of
// that article 430'd, and the health sweep condemned a live release.
func (c *Conn) cmdLine(expectCode uint, cmd string) (code uint, line string, err error) {
	if c.close {
		return 0, "", ProtocolError("connection closed")
	}
	if c.br != nil {
		if err := c.br.discard(); err != nil {
			return 0, "", err
		}
		c.br = nil
	}
	// CR/LF in an id is command injection into the pooled connection:
	// replies shift one command behind for the connection's remaining life,
	// misattributing present/missing across every later article. Refuse it
	// before any byte goes out, so the connection stays usable.
	if strings.ContainsAny(cmd, "\r\n") {
		return 0, "", ProtocolError("command contains CR/LF")
	}
	if _, err := fmt.Fprintf(c.conn, "%s\r\n", cmd); err != nil {
		return 0, "", err
	}
	line, err = c.r.ReadString('\n')
	if err != nil {
		return 0, "", err
	}
	line = strings.TrimSpace(line)
	if len(line) < 4 || line[3] != ' ' {
		return 0, "", ProtocolError("short response: " + line)
	}
	i, err := strconv.ParseUint(line[0:3], 10, 0)
	if err != nil {
		return 0, "", ProtocolError("invalid response code: " + line)
	}
	code = uint(i)
	line = line[4:]
	if 1 <= expectCode && expectCode < 10 && code/100 != expectCode ||
		10 <= expectCode && expectCode < 100 && code/10 != expectCode ||
		100 <= expectCode && expectCode < 1000 && code != expectCode {
		err = Error{code, line}
	}
	return
}

// ModeReader switches the NNTP server to "reader" mode, if it
// is a mode-switching server.
func (c *Conn) ModeReader() error {
	_, _, err := c.cmd(20, "MODE READER")
	return err
}

// NewGroups returns a list of groups added since the given time.
func (c *Conn) NewGroups(since time.Time) ([]*Group, error) {
	if _, _, err := c.cmd(231, "NEWGROUPS %s GMT", since.Format(timeFormatNew)); err != nil {
		return nil, err
	}
	return c.readGroups()
}

func (c *Conn) readGroups() ([]*Group, error) {
	lines, err := c.readStrings()
	if err != nil {
		return nil, err
	}
	return parseGroups(lines)
}

// NewNews returns a list of the IDs of articles posted
// to the given group since the given time.
func (c *Conn) NewNews(group string, since time.Time) ([]string, error) {
	if _, _, err := c.cmd(230, "NEWNEWS %s %s GMT", group, since.Format(timeFormatNew)); err != nil {
		return nil, err
	}

	id, err := c.readStrings()
	if err != nil {
		return nil, err
	}

	sort.Strings(id)
	w := 0
	for r, s := range id {
		if r == 0 || id[r-1] != s {
			id[w] = s
			w++
		}
	}
	id = id[0:w]

	return id, nil
}

// Overview of a message returned by OVER command.
type MessageOverview struct {
	MessageNumber int       // Message number in the group
	Subject       string    // Subject header value. Empty if the header is missing.
	From          string    // From header value. Empty is the header is missing.
	Date          time.Time // Parsed Date header value. Zero if the header is missing or unparseable.
	MessageId     string    // Message-Id header value. Empty is the header is missing.
	References    []string  // Message-Id's of referenced messages (References header value, split on spaces). Empty if the header is missing.
	Bytes         int       // Message size in bytes, called :bytes metadata item in RFC3977.
	Lines         int       // Message size in lines, called :lines metadata item in RFC3977.
	Extra         []string  // Any additional fields returned by the server, tab-separated.
	// Xref is the server's own record of which newsgroups it filed this article
	// into, and at which article number in each: "server grp.a:123 grp.b:456".
	// Empty when the server does not include it in overview.
	//
	// RFC 5536 s3.2.14 defines the header, and says user agents use it "to avoid
	// multiple processing of crossposted articles" — which is exactly what an
	// indexer wants, because a crosspost is ONE article filed under several
	// groups (RFC 5536 s1.5) and crawling those groups separately otherwise
	// yields it once per group with no way to tell.
	//
	// It arrives as an ordinary extra overview field. The RFC 3977 s8.4
	// convention is that a field listed in LIST OVERVIEW.FMT with a ":full"
	// suffix carries its own header name inline, and Xref is conventionally
	// listed as "Xref:full" — INN requires it and will not start without it. So
	// the value is self-identifying and can be recognised by prefix without
	// consulting the format at all, which is what parseOverview does. Use
	// OverviewFmt only to diagnose a server that does not send it.
	Xref string
}

// OverviewStats accounts for every line an OVER response carried versus what
// parsed. The four drop reasons used to be bare `continue`s — invisible — and
// a consumer recording per-range coverage after a fetch (the loon usenet
// crawler does) then treats the dropped articles as offered-and-absent
// FOREVER: coverage says "fetched", nothing re-reads the range, and a
// provider quirk (an extra tab in a subject, a non-numeric byte count)
// becomes permanent silent content loss. Counting the drops is what lets the
// consumer notice the quirk instead of inheriting it as truth.
type OverviewStats struct {
	Lines         int // response lines received (excluding the terminator)
	Parsed        int // lines that became MessageOverviews
	DroppedFields int // fewer than 8 tab-separated fields
	DroppedNumber int // unparseable message number
	DroppedNoID   int // empty message-id
	DroppedBytes  int // unparseable byte count
}

// Dropped is the total lines lost to all reasons.
func (s OverviewStats) Dropped() int {
	return s.DroppedFields + s.DroppedNumber + s.DroppedNoID + s.DroppedBytes
}

// Overview returns overviews of all messages in the current group with message number between
// begin and end, inclusive. WireBytes is the actual bytes received on the wire.
func (c *Conn) Overview(begin, end int) ([]MessageOverview, int64, error) {
	res, wire, _, err := c.OverviewWithStats(begin, end)
	return res, wire, err
}

// OverviewWithStats is Overview plus the parse accounting.
func (c *Conn) OverviewWithStats(begin, end int) ([]MessageOverview, int64, OverviewStats, error) {
	var stats OverviewStats
	// Which verb this server answers is a property of the SERVER, so it is
	// decided once and remembered. Probing per call is not free: a server that
	// implements only XOVER (frugalusenet does not implement OVER) answered a
	// failed OVER before every single batch, and the crawler issues up to
	// 20,000 batches a round.
	switch c.overCmd {
	case "OVER", "XOVER":
		if _, _, err := c.cmd(224, c.overCmd+" %d-%d", begin, end); err != nil {
			return nil, 0, stats, err
		}
	default:
		_, _, err := c.cmd(224, "OVER %d-%d", begin, end)
		if err == nil {
			c.overCmd = "OVER"
			break
		}
		// Fall back to XOVER for servers that predate RFC 3977.
		_, _, err2 := c.cmd(224, "XOVER %d-%d", begin, end)
		if err2 != nil {
			// BOTH errors, and err2 first. Returning only the OVER error --
			// which is what this did -- reports "500 command unimplemented" on
			// a server that simply does not implement OVER, hiding whatever
			// XOVER actually said. That is the error an operator has to
			// diagnose from, and it was never visible.
			return nil, 0, stats, fmt.Errorf("overview failed: XOVER: %w (OVER: %v)", err2, err)
		}
		c.overCmd = "XOVER"
	}

	lines, err := c.readStrings()
	if err != nil {
		return nil, 0, stats, err
	}
	stats.Lines = len(lines)

	// Track actual wire bytes for accurate throughput measurement.
	var wireBytes int64
	for _, line := range lines {
		wireBytes += int64(len(line)) + 2 // +2 for \r\n
	}

	result := make([]MessageOverview, 0, len(lines))
	for _, line := range lines {
		overview := MessageOverview{}
		ss := strings.SplitN(strings.TrimSpace(line), "\t", 9)
		if len(ss) < 8 {
			stats.DroppedFields++
			continue
		}
		overview.MessageNumber, err = strconv.Atoi(ss[0])
		if err != nil {
			stats.DroppedNumber++
			continue
		}
		overview.Subject = ss[1]
		overview.From = ss[2]
		overview.Date, err = parseDate(ss[3])
		if err != nil {
			overview.Date = time.Time{}
		}
		overview.MessageId = ss[4]
		if overview.MessageId == "" {
			stats.DroppedNoID++
			continue
		}
		overview.References = strings.Split(ss[5], " ")
		overview.Bytes, err = strconv.Atoi(ss[6])
		if err != nil {
			stats.DroppedBytes++
			continue
		}
		overview.Lines, err = strconv.Atoi(ss[7])
		if err != nil {
			overview.Lines = 0 // non-fatal
		}
		if len(ss) > 8 && ss[8] != "" {
			// ss[8] is everything past the eight mandatory fields, still
			// tab-joined because SplitN stopped there. Split it properly so a
			// caller can see individual extra fields rather than one blob.
			overview.Extra = strings.Split(ss[8], "	")
			for _, f := range overview.Extra {
				// Case-insensitive: the header name is "Xref" but servers are
				// not required to match case, and a mismatch here silently
				// disables crosspost detection rather than failing loudly.
				if len(f) >= 5 && strings.EqualFold(f[:5], "xref:") {
					overview.Xref = strings.TrimSpace(f[5:])
					break
				}
			}
		}
		result = append(result, overview)
	}
	stats.Parsed = len(result)
	return result, wireBytes, stats, nil
}

// parseGroups is used to parse a list of group states.
func parseGroups(lines []string) ([]*Group, error) {
	res := make([]*Group, 0)
	for _, line := range lines {
		ss := strings.SplitN(strings.TrimSpace(line), " ", 4)
		if len(ss) < 4 {
			return nil, ProtocolError("short group info line: " + line)
		}
		high, err := strconv.Atoi(ss[1])
		if err != nil {
			return nil, ProtocolError("bad number in line: " + line)
		}
		low, err := strconv.Atoi(ss[2])
		if err != nil {
			return nil, ProtocolError("bad number in line: " + line)
		}
		res = append(res, &Group{ss[0], high, low, ss[3]})
	}
	return res, nil
}

// Capabilities returns a list of features this server performs.
// Not all servers support capabilities.
func (c *Conn) Capabilities() ([]string, error) {
	if _, _, err := c.cmd(101, "CAPABILITIES"); err != nil {
		return nil, err
	}
	return c.readStrings()
}

// OverviewFmt returns the server's overview field order (LIST OVERVIEW.FMT,
// RFC 3977 s8.4) — the names of the fields OVER emits, in order.
//
// It exists to answer one operational question that is otherwise unanswerable:
// does this provider include Xref in overview? Xref is how a crosspost can be
// recognised without fetching the article twice, and a provider that omits it
// silently degrades an indexer to per-group duplicates with nothing to see. The
// parser does not need this — a ":full" field carries its own header name, so
// MessageOverview.Xref is populated by prefix — but "the field is absent"
// and "our parser missed it" look identical without asking the server directly.
//
// The response conventionally omits the first seven mandatory fields or lists
// them explicitly depending on the server, so callers should look for the NAME
// they care about rather than assuming a column index.
func (c *Conn) OverviewFmt() ([]string, error) {
	if _, _, err := c.cmd(215, "LIST OVERVIEW.FMT"); err != nil {
		return nil, err
	}
	lines, err := c.readStrings()
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(lines))
	for _, l := range lines {
		if l = strings.TrimSpace(l); l != "" {
			out = append(out, l)
		}
	}
	return out, nil
}

// Date returns the current time on the server.
// Typically the time is later passed to NewGroups or NewNews.
func (c *Conn) Date() (time.Time, error) {
	_, line, err := c.cmd(111, "DATE")
	if err != nil {
		return time.Time{}, err
	}
	t, err := time.Parse(timeFormatDate, line)
	if err != nil {
		return time.Time{}, ProtocolError("invalid time: " + line)
	}
	return t, nil
}

// List returns a list of groups present on the server.
// Valid forms are:
//
//	List() - return active groups
//	List(keyword) - return different kinds of information about groups
//	List(keyword, pattern) - filter groups against a glob-like pattern called a wildmat
func (c *Conn) List(a ...string) ([]string, error) {
	if len(a) > 2 {
		return nil, ProtocolError("List only takes up to 2 arguments")
	}
	cmd := "LIST"
	if len(a) > 0 {
		cmd += " " + a[0]
		if len(a) > 1 {
			cmd += " " + a[1]
		}
	}
	if _, _, err := c.cmdLine(215, cmd); err != nil {
		return nil, err
	}
	return c.readStrings()
}

// Group changes the current group.
func (c *Conn) Group(group string) (number, low, high int, err error) {
	_, line, err := c.cmd(211, "GROUP %s", group)
	if err != nil {
		return
	}

	ss := strings.SplitN(line, " ", 4) // intentional -- we ignore optional message
	if len(ss) < 3 {
		err = ProtocolError("bad group response: " + line)
		return
	}

	var n [3]int
	for i, _ := range n {
		c, e := strconv.Atoi(ss[i])
		if e != nil {
			err = ProtocolError("bad group response: " + line)
			return
		}
		n[i] = c
	}
	number, low, high = n[0], n[1], n[2]
	return
}

// Help returns the server's help text.
func (c *Conn) Help() (io.Reader, error) {
	if _, _, err := c.cmd(100, "HELP"); err != nil {
		return nil, err
	}
	return c.body(), nil
}

// nextLastStat performs the work for NEXT, LAST, and STAT.
func (c *Conn) nextLastStat(cmd, id string) (string, string, error) {
	_, line, err := c.cmdLine(223, maybeId(cmd, id))
	if err != nil {
		return "", "", err
	}
	ss := strings.SplitN(line, " ", 3) // optional comment ignored
	if len(ss) < 2 {
		return "", "", ProtocolError("Bad response to " + cmd + ": " + line)
	}
	return ss[0], ss[1], nil
}

// Stat looks up the message with the given id and returns its
// message number in the current group, and vice versa.
// The returned message number can be "0" if the current group
// isn't one of the groups the message was posted to.
func (c *Conn) Stat(id string) (number, msgid string, err error) {
	return c.nextLastStat("STAT", id)
}

// Last selects the previous article, returning its message number and id.
func (c *Conn) Last() (number, msgid string, err error) {
	return c.nextLastStat("LAST", "")
}

// Next selects the next article, returning its message number and id.
func (c *Conn) Next() (number, msgid string, err error) {
	return c.nextLastStat("NEXT", "")
}

// ArticleText returns the article named by id as an io.Reader.
// The article is in plain text format, not NNTP wire format.
func (c *Conn) ArticleText(id string) (io.Reader, error) {
	if _, _, err := c.cmdLine(220, maybeId("ARTICLE", id)); err != nil {
		return nil, err
	}
	return c.body(), nil
}

// Article returns the article named by id as an *Article.
func (c *Conn) Article(id string) (*Article, error) {
	if _, _, err := c.cmdLine(220, maybeId("ARTICLE", id)); err != nil {
		return nil, err
	}
	r := bufio.NewReader(c.body())
	res, err := c.readHeader(r)
	if err != nil {
		return nil, err
	}
	res.Body = r
	return res, nil
}

// HeadText returns the header for the article named by id as an io.Reader.
// The article is in plain text format, not NNTP wire format.
func (c *Conn) HeadText(id string) (io.Reader, error) {
	if _, _, err := c.cmdLine(221, maybeId("HEAD", id)); err != nil {
		return nil, err
	}
	return c.body(), nil
}

// Head returns the header for the article named by id as an *Article.
// The Body field in the Article is nil.
func (c *Conn) Head(id string) (*Article, error) {
	if _, _, err := c.cmdLine(221, maybeId("HEAD", id)); err != nil {
		return nil, err
	}
	return c.readHeader(bufio.NewReader(c.body()))
}

// Body returns the body for the article named by id as an io.Reader.
func (c *Conn) Body(id string) (io.Reader, error) {
	if _, _, err := c.cmdLine(222, maybeId("BODY", id)); err != nil {
		return nil, err
	}
	return c.body(), nil
}

// RawPost reads a text-formatted article from r and posts it to the server.
func (c *Conn) RawPost(r io.Reader) error {
	if _, _, err := c.cmd(3, "POST"); err != nil {
		return err
	}
	br := bufio.NewReader(r)
	eof := false
	for {
		line, err := br.ReadString('\n')
		if err == io.EOF {
			eof = true
		} else if err != nil {
			return err
		}
		if eof && len(line) == 0 {
			break
		}
		if strings.HasSuffix(line, "\n") {
			line = line[0 : len(line)-1]
		}
		var prefix string
		if strings.HasPrefix(line, ".") {
			prefix = "."
		}
		_, err = fmt.Fprintf(c.conn, "%s%s\r\n", prefix, line)
		if err != nil {
			return err
		}
		if eof {
			break
		}
	}

	if _, _, err := c.cmd(240, "."); err != nil {
		return err
	}
	return nil
}

// Post posts an article to the server.
func (c *Conn) Post(a *Article) error {
	return c.RawPost(&articleReader{a: a})
}

// Quit sends the QUIT command and closes the connection to the server.
func (c *Conn) Quit() error {
	_, _, err := c.cmd(0, "QUIT")
	c.conn.Close()
	c.close = true
	return err
}

// Functions after this point are mostly copy-pasted from http
// (though with some modifications). They should be factored out to
// a common library.

// Read a line of bytes (up to \n) from b.
// Give up if the line exceeds maxLineLength.
// The returned bytes are a pointer into storage in
// the bufio, so they are only valid until the next bufio read.
func readLineBytes(b *bufio.Reader) (p []byte, err error) {
	if p, err = b.ReadSlice('\n'); err != nil {
		// We always know when EOF is coming.
		// If the caller asked for a line, there should be a line.
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		return nil, err
	}

	// Chop off trailing white space.
	var i int
	for i = len(p); i > 0; i-- {
		if c := p[i-1]; c != ' ' && c != '\r' && c != '\t' && c != '\n' {
			break
		}
	}
	return p[0:i], nil
}

var colon = []byte{':'}

// Read a key/value pair from b.
// A key/value has the form Key: Value\r\n
// and the Value can continue on multiple lines if each continuation line
// starts with a space/tab.
func readKeyValue(b *bufio.Reader) (key, value string, err error) {
	line, e := readLineBytes(b)
	if e == io.ErrUnexpectedEOF {
		return "", "", nil
	} else if e != nil {
		return "", "", e
	}
	if len(line) == 0 {
		return "", "", nil
	}

	// Scan first line for colon.
	i := bytes.Index(line, colon)
	if i < 0 {
		goto Malformed
	}

	key = string(line[0:i])
	if strings.Index(key, " ") >= 0 {
		// Key field has space - no good.
		goto Malformed
	}

	// Skip initial space before value.
	for i++; i < len(line); i++ {
		if line[i] != ' ' && line[i] != '\t' {
			break
		}
	}
	value = string(line[i:])

	// Look for extension lines, which must begin with space.
	for {
		c, e := b.ReadByte()
		if c != ' ' && c != '\t' {
			if e != io.EOF {
				b.UnreadByte()
			}
			break
		}

		// Eat leading space.
		for c == ' ' || c == '\t' {
			if c, e = b.ReadByte(); e != nil {
				if e == io.EOF {
					e = io.ErrUnexpectedEOF
				}
				return "", "", e
			}
		}
		b.UnreadByte()

		// Read the rest of the line and add to value.
		if line, e = readLineBytes(b); e != nil {
			return "", "", e
		}
		value += " " + string(line)
	}
	return key, value, nil

Malformed:
	return "", "", ProtocolError("malformed header line: " + string(line))
}

// Internal. Parses headers in NNTP articles. Most of this is stolen from the http package,
// and it should probably be split out into a generic RFC822 header-parsing package.
func (c *Conn) readHeader(r *bufio.Reader) (res *Article, err error) {
	res = new(Article)
	res.Header = make(map[string][]string)
	for {
		var key, value string
		if key, value, err = readKeyValue(r); err != nil {
			return nil, err
		}
		if key == "" {
			break
		}
		key = textproto.CanonicalMIMEHeaderKey(key)
		// RFC 3977 says nothing about duplicate keys' values being equivalent to
		// a single key joined with commas, so we keep all values seperate.
		oldvalue, present := res.Header[key]
		if present {
			sv := make([]string, 0)
			sv = append(sv, oldvalue...)
			sv = append(sv, value)
			res.Header[key] = sv
		} else {
			res.Header[key] = []string{value}
		}
	}
	return res, nil
}
