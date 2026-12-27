package main

import (
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
)

// pollInterval is how often the upstream mailbox is polled when the server
// does not support IDLE.
const pollInterval = 30 * time.Second

// flagRecent is not defined by go-imap v2, as it was removed in IMAP4rev2.
const flagRecent imap.Flag = "\\Recent"

func remove(c *imapclient.Client, uids []imap.UID) error {
	if len(uids) == 0 {
		return nil
	}
	set := imap.UIDSetNum(uids...)
	flags := &imap.StoreFlags{
		Op:     imap.StoreFlagsAdd,
		Silent: true,
		Flags:  []imap.Flag{imap.FlagDeleted},
	}
	if err := c.Store(set, flags, nil).Close(); err != nil {
		return err
	}
	if c.Caps().Has(imap.CapUIDPlus) {
		return c.UIDExpunge(set).Close()
	}
	return c.Expunge().Close()
}

// appendFlags returns the flags of an upstream message that can be set on
// the appended message. \Recent cannot be set by clients, and \Deleted only
// marks the upstream message for removal.
func appendFlags(flags []imap.Flag) []imap.Flag {
	var r []imap.Flag
	for _, f := range flags {
		if f != flagRecent && f != imap.FlagDeleted {
			r = append(r, f)
		}
	}
	return r
}

// appendMessage streams a message to the mailbox. The caller must Wait for
// the returned command.
func appendMessage(c *imapclient.Client, mailbox string, flags []imap.Flag, date time.Time, size int64, r io.Reader) (*imapclient.AppendCommand, error) {
	cmd := c.Append(mailbox, size, &imap.AppendOptions{
		Flags: flags,
		Time:  date,
	})
	if _, err := io.Copy(cmd, r); err != nil {
		cmd.Close()
		return nil, err
	}
	if err := cmd.Close(); err != nil {
		return nil, err
	}
	return cmd, nil
}

// readErrReader records the error of the underlying reader, to tell
// upstream read errors from downstream write errors.
type readErrReader struct {
	r   io.Reader
	err error
}

func (r *readErrReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	if err != nil && err != io.EOF {
		r.err = err
	}
	return n, err
}

// fetchBody starts fetching the body of a message. The caller must Close the
// returned command after reading the body. The body is nil if the message
// does not exist anymore.
func fetchBody(c *imapclient.Client, uid imap.UID, section *imap.FetchItemBodySection) (*imapclient.FetchCommand, imap.LiteralReader) {
	cmd := c.Fetch(imap.UIDSetNum(uid), &imap.FetchOptions{
		UID:         true,
		BodySection: []*imap.FetchItemBodySection{section},
	})
	msg := cmd.Next()
	if msg == nil {
		return cmd, nil
	}
	for {
		item := msg.Next()
		if item == nil {
			return cmd, nil
		}
		if body, ok := item.(imapclient.FetchItemDataBodySection); ok && body.Literal != nil {
			return cmd, body.Literal
		}
	}
}

type Config struct {
	upstreamURL        string
	upstreamUsername   string
	upstreamPassword   string
	upstreamFolder     string
	downstreamURL      string
	downstreamUsername string
	downstreamPassword string
	downstreamFolder   string
	sync               bool
	move               bool
	verbose            bool
}

// State is kept across reconnections.
type State struct {
	uidValidity uint32
	// lastUID is the last upstream UID copied, in copy mode.
	lastUID imap.UID
	// failed holds the upstream UIDs that downstream refused.
	failed map[imap.UID]bool
}

var logOut = log.New(os.Stdout, "", 0)
var logErr = log.New(os.Stderr, "err: ", 0)

func main() {
	var c Config
	flag.StringVar(&c.upstreamURL, "upstream-url", "", "upstream server url")
	flag.StringVar(&c.upstreamUsername, "upstream-username", "", "upstream server username")
	flag.StringVar(&c.upstreamPassword, "upstream-password", "", "upstream server password")
	flag.StringVar(&c.upstreamFolder, "upstream-folder", "INBOX", "upstream folder")
	flag.StringVar(&c.downstreamURL, "downstream-url", "", "downstream server url")
	flag.StringVar(&c.downstreamUsername, "downstream-username", "", "downstream server username")
	flag.StringVar(&c.downstreamPassword, "downstream-password", "", "downstream server password")
	flag.StringVar(&c.downstreamFolder, "downstream-folder", "", "downstream folder (defaults to upstream folder)")
	flag.BoolVar(&c.sync, "sync", false, "continuously sync mails rather than copying once")
	flag.BoolVar(&c.move, "move", false, "move existing messages instead of copying")
	flag.BoolVar(&c.verbose, "verbose", false, "print debug logs to stdout")
	flag.Parse()
	if c.downstreamFolder == "" {
		c.downstreamFolder = c.upstreamFolder
	}

	var state State
	for {
		err := run(&c, &state)
		if err != nil {
			logErr.Println(err)
		} else {
			break
		}
		time.Sleep(1 * time.Minute)
	}
}

func run(c *Config, state *State) error {
	dc, err := imapclient.DialTLS(c.downstreamURL, &imapclient.Options{
		TLSConfig: &tls.Config{
			InsecureSkipVerify: true,
		},
	})
	if err != nil {
		return fmt.Errorf("dialing downstream: %v", err)
	}
	defer dc.Close()
	defer dc.Logout()
	if err := dc.Login(c.downstreamUsername, c.downstreamPassword).Wait(); err != nil {
		return fmt.Errorf("login to downstream: %v", err)
	}
	// select the mailbox to check if it exists; if it does not, create it.
	if _, err := dc.Select(c.downstreamFolder, &imap.SelectOptions{ReadOnly: true}).Wait(); err != nil {
		if err := dc.Create(c.downstreamFolder, nil).Wait(); err != nil {
			return fmt.Errorf("creating downstream mailbox: %v", err)
		}
	}

	updates := make(chan struct{}, 1)
	uc, err := imapclient.DialTLS(c.upstreamURL, &imapclient.Options{
		TLSConfig: &tls.Config{
			InsecureSkipVerify: true,
		},
		UnilateralDataHandler: &imapclient.UnilateralDataHandler{
			Mailbox: func(data *imapclient.UnilateralDataMailbox) {
				if data.NumMessages == nil {
					return
				}
				if c.verbose {
					logOut.Printf("upstream now has %v messages", *data.NumMessages)
				}
				select {
				case updates <- struct{}{}:
				default:
				}
			},
		},
	})
	if err != nil {
		return fmt.Errorf("dialing upstream: %v", err)
	}
	defer uc.Close()
	defer uc.Logout()
	if err := uc.Login(c.upstreamUsername, c.upstreamPassword).Wait(); err != nil {
		return fmt.Errorf("login to upstream: %v", err)
	}
	mbox, err := uc.Select(c.upstreamFolder, &imap.SelectOptions{ReadOnly: !c.move}).Wait()
	if err != nil {
		return fmt.Errorf("selecting upstream mailbox: %v", err)
	}
	if mbox.UIDValidity != state.uidValidity {
		state.uidValidity = mbox.UIDValidity
		state.lastUID = 0
		state.failed = make(map[imap.UID]bool)
	}

	bodySection := &imap.FetchItemBodySection{
		Peek: true,
	}
	options := &imap.FetchOptions{
		UID:          true,
		Flags:        true,
		InternalDate: true,
	}

	for {
		criteria := &imap.SearchCriteria{}
		if !c.move {
			var after imap.UIDSet
			after.AddRange(state.lastUID+1, 0)
			criteria.UID = []imap.UIDSet{after}
		}
		search, err := uc.UIDSearch(criteria, nil).Wait()
		if err != nil {
			return fmt.Errorf("searching upstream messages: %v", err)
		}
		var uids imap.UIDSet
		for _, uid := range search.AllUIDs() {
			// UID ranges ending with * always match the last message
			if uid > state.lastUID && !state.failed[uid] {
				uids.AddNum(uid)
			}
		}

		if len(uids) > 0 {
			if c.verbose {
				logOut.Printf("processing upstream messages %v", uids)
			}

			msgs, err := uc.Fetch(uids, options).Collect()
			if err != nil {
				return fmt.Errorf("fetching upstream messages: %v", err)
			}
			var removeUIDs []imap.UID
			// remove the messages already appended before reconnecting, to
			// avoid appending them again
			fail := func(err error) error {
				if err := remove(uc, removeUIDs); err != nil {
					logErr.Printf("deleting upstream messages: %v", err)
				}
				return err
			}
			for _, msg := range msgs {
				if c.verbose {
					logOut.Printf("appending message %v to downstream", msg.UID)
				}
				// only skip the message after a reconnection once it is handled
				handled := func() {
					if !c.move && msg.UID > state.lastUID {
						state.lastUID = msg.UID
					}
				}
				fetch, literal := fetchBody(uc, msg.UID, bodySection)
				if literal == nil {
					if err := fetch.Close(); err != nil {
						return fail(fmt.Errorf("fetching upstream message: %v", err))
					}
					handled()
					continue
				}
				body := &readErrReader{r: literal}
				cmd, err := appendMessage(dc, c.downstreamFolder, appendFlags(msg.Flags), msg.InternalDate, literal.Size(), body)
				// finish reading the message before sending other upstream
				// commands, even if the append failed
				fetchErr := fetch.Close()
				if body.err != nil {
					return fail(fmt.Errorf("fetching upstream message: %v", body.err))
				}
				if err != nil {
					return fail(fmt.Errorf("appending message to downstream: %v", err))
				}
				if fetchErr != nil {
					return fail(fmt.Errorf("fetching upstream message: %v", fetchErr))
				}
				if _, err := cmd.Wait(); err != nil {
					var imapErr *imap.Error
					if !errors.As(err, &imapErr) {
						return fail(fmt.Errorf("appending message to downstream: %v", err))
					}
					// the server refused the message, e.g. because it is malformed
					logErr.Printf("appending message %v to downstream: %v", msg.UID, err)
					state.failed[msg.UID] = true
					handled()
					continue
				}
				handled()
				if c.move {
					removeUIDs = append(removeUIDs, msg.UID)
				}
			}
			if err := remove(uc, removeUIDs); err != nil {
				return fmt.Errorf("deleting upstream messages: %v", err)
			}
			if c.verbose {
				logOut.Printf("processed upstream messages")
			}
		}
		if !c.sync {
			return nil
		}
		if !uc.Caps().Has(imap.CapIdle) {
			select {
			case <-updates:
			case <-time.After(pollInterval):
			case <-uc.Closed():
				return fmt.Errorf("upstream connection closed")
			case <-dc.Closed():
				return fmt.Errorf("downstream connection closed")
			}
			if err := uc.Noop().Wait(); err != nil {
				return err
			}
			continue
		}
		idle, err := uc.Idle()
		if err != nil {
			return err
		}
		select {
		case <-updates:
		case <-uc.Closed():
			idle.Close()
			return fmt.Errorf("upstream connection closed")
		case <-dc.Closed():
			idle.Close()
			idle.Wait()
			return fmt.Errorf("downstream connection closed")
		}
		if err := idle.Close(); err != nil {
			return err
		}
		if err := idle.Wait(); err != nil {
			return err
		}
	}
}
