.POSIX:
.SUFFIXES:

GO       ?= go
RM       ?= rm
INSTALL  ?= install
GOFLAGS  ?=
PREFIX   ?= /usr/local
BINDIR   ?= bin

all: imap-forward

imap-forward:
	$(GO) build -trimpath $(GOFLAGS) .

clean:
	$(RM) -f imap-forward

install:
	$(INSTALL) -d $(DESTDIR)$(PREFIX)/$(BINDIR)
	$(INSTALL) -m755 imap-forward $(DESTDIR)$(PREFIX)/$(BINDIR)/imap-forward

uninstall:
	$(RM) -f $(DESTDIR)$(PREFIX)/$(BINDIR)/imap-forward

.PHONY: all imap-forward clean install uninstall
