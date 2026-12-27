package main

import (
	"crypto/tls"
	"flag"
	"fmt"
	"log"
	"os"
	"sync"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
)

// pollInterval is how often the upstream mailbox is polled when the server
// does not support IDLE.
const pollInterval = 30 * time.Second

func fetchForEach(c *imapclient.Client, start int, end int, options *imap.FetchOptions, f func(message *imapclient.FetchMessageBuffer) error) error {
	var set imap.SeqSet
	set.AddRange(uint32(start), uint32(end))
	cmd := c.Fetch(set, options)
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

func remove(c *imapclient.Client, q ...int) (int, error) {
	if len(q) == 0 {
		return 0, nil
	}
	var set imap.SeqSet
	for _, v := range q {
		set.AddNum(uint32(v))
	}
	flags := &imap.StoreFlags{
		Op:     imap.StoreFlagsAdd,
		Silent: true,
		Flags:  []imap.Flag{imap.FlagDeleted},
	}
	if err := c.Store(set, flags, nil).Close(); err != nil {
		return 0, err
	}
	expunged, err := c.Expunge().Collect()
	if err != nil {
		return 0, err
	}
	return len(expunged), nil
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

	for {
		err := run(&c)
		if err != nil {
			logErr.Println(err)
		} else {
			break
		}
		time.Sleep(1 * time.Minute)
	}
}

func run(c *Config) error {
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

	updateCond := sync.Cond{
		L: &sync.Mutex{},
	}
	defer updateCond.Broadcast()

	lastCount := 0
	newCount := 0

	uc, err := imapclient.DialTLS(c.upstreamURL, &imapclient.Options{
		TLSConfig: &tls.Config{
			InsecureSkipVerify: true,
		},
		UnilateralDataHandler: &imapclient.UnilateralDataHandler{
			Mailbox: func(data *imapclient.UnilateralDataMailbox) {
				if data.NumMessages == nil {
					return
				}
				updateCond.L.Lock()
				newCount = int(*data.NumMessages)
				if c.verbose {
					logOut.Printf("adding messages: upstream now has %v messages", newCount)
				}
				updateCond.Broadcast()
				updateCond.L.Unlock()
			},
			Expunge: func(seqNum uint32) {
				updateCond.L.Lock()
				lastCount--
				newCount--
				if c.verbose {
					logOut.Printf("removing message: upstream now has %v messages", newCount)
				}
				updateCond.Broadcast()
				updateCond.L.Unlock()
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
	updateCond.L.Lock()
	newCount = int(mbox.NumMessages)
	updateCond.L.Unlock()

	for {
		updateCond.L.Lock()
		newCountLocal := newCount
		lastCountLocal := lastCount
		updateCond.L.Unlock()

		if newCountLocal > lastCountLocal {
			if c.verbose {
				logOut.Printf("processing upstream messages %v to %v", lastCountLocal+1, newCountLocal)
			}

			bodySection := &imap.FetchItemBodySection{
				Peek: true,
			}
			options := &imap.FetchOptions{
				Flags:        true,
				InternalDate: true,
				BodySection:  []*imap.FetchItemBodySection{bodySection},
			}

			var removeIDs []int
			err := fetchForEach(uc, lastCountLocal+1, newCountLocal, options, func(msg *imapclient.FetchMessageBuffer) error {
				if c.verbose {
					logOut.Printf("appending message %v to downstream", int(msg.SeqNum))
				}
				if err := appendMessage(dc, c.downstreamFolder, msg.Flags, msg.InternalDate, msg.FindBodySection(bodySection)); err != nil {
					if dc.State() == imap.ConnStateLogout {
						return fmt.Errorf("appending message to downstream: %v", err)
					}
					logErr.Printf("appending message to downstream: %v", err)
					return nil
				}
				if c.move {
					removeIDs = append(removeIDs, int(msg.SeqNum))
				}
				return nil
			})
			if err != nil {
				return fmt.Errorf("fetching upstream messages: %v", err)
			}
			updateCond.L.Lock()
			lastCount = newCountLocal
			updateCond.L.Unlock()
			removed, err := remove(uc, removeIDs...)
			if err != nil {
				return fmt.Errorf("deleting upstream messages: %v", err)
			}
			updateCond.L.Lock()
			lastCount -= removed
			newCount -= removed
			updateCond.L.Unlock()
			if c.verbose {
				logOut.Printf("processed upstream messages, upstream now has %v messages", newCountLocal)
			}
		}
		if !c.sync {
			return nil
		}
		if !uc.Caps().Has(imap.CapIdle) {
			select {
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
		updateCh := make(chan struct{}, 1)
		go func() {
			updateCond.L.Lock()
			updateCond.Wait()
			updateCond.L.Unlock()
			updateCh <- struct{}{}
		}()
		select {
		case <-updateCh:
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
