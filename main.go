package main

import (
	"crypto/tls"
	"flag"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
)

// pollInterval is how often the upstream mailbox is polled when the server
// does not support IDLE.
const pollInterval = 30 * time.Second

func fetchForEach(c *imapclient.Client, uids imap.UIDSet, options *imap.FetchOptions, f func(message *imapclient.FetchMessageBuffer) error) error {
	cmd := c.Fetch(uids, options)
	var ferr error
	for {
		data := cmd.Next()
		if data == nil {
			break
		}
		msg, err := data.Collect()
		if err != nil {
			cmd.Close()
			return err
		}
		if ferr == nil {
			ferr = f(msg)
		}
	}
	if err := cmd.Close(); ferr == nil {
		ferr = err
	}
	return ferr
}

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

func appendMessage(c *imapclient.Client, mailbox string, flags []imap.Flag, date time.Time, body []byte) error {
	cmd := c.Append(mailbox, int64(len(body)), &imap.AppendOptions{
		Flags: flags,
		Time:  date,
	})
	if _, err := cmd.Write(body); err != nil {
		cmd.Close()
		return err
	}
	if err := cmd.Close(); err != nil {
		return err
	}
	_, err := cmd.Wait()
	return err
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
		BodySection:  []*imap.FetchItemBodySection{bodySection},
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

			var removeUIDs []imap.UID
			err := fetchForEach(uc, uids, options, func(msg *imapclient.FetchMessageBuffer) error {
				if c.verbose {
					logOut.Printf("appending message %v to downstream", msg.UID)
				}
				// only skip the message after a reconnection once it is handled
				handled := func() {
					if !c.move && msg.UID > state.lastUID {
						state.lastUID = msg.UID
					}
				}
				if err := appendMessage(dc, c.downstreamFolder, msg.Flags, msg.InternalDate, msg.FindBodySection(bodySection)); err != nil {
					if dc.State() == imap.ConnStateLogout {
						return fmt.Errorf("appending message to downstream: %v", err)
					}
					logErr.Printf("appending message %v to downstream: %v", msg.UID, err)
					state.failed[msg.UID] = true
					handled()
					return nil
				}
				handled()
				if c.move {
					removeUIDs = append(removeUIDs, msg.UID)
				}
				return nil
			})
			if err != nil {
				return fmt.Errorf("fetching upstream messages: %v", err)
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
