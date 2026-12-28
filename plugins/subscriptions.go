package plugins

import (
	"maps"
	"slices"
	"sync"
)

// Only embedded modules can declare where the host sends a subscription credential.
type Subscription struct {
	Gateway *struct {
		DefaultToken, PortFile string
		Reports                map[string]struct{ Path, OnLogin string }
	}
	Protocol, Label, Plans, Alias                                            string
	Issuer, Auth, Token, Client, Scope, RefreshScope, Host, Listen, Callback string
	Params                                                                   map[string]string
	Nonce                                                                    bool
	Device                                                                   struct {
		ID, AlternateCode, Start, Poll, Verify, Callback, Unavailable string
		Pending                                                       []int
	}
	Claims, Account, Plan, AccountHeader, AccountError string
	Headers, UsageHeaders                              map[string]string
	Models, Usage, TrimBase, UsageAccountHeader, Quota string
	Replacements                                       map[string]string
	module                                             func() (*Module, error)
	encoder                                            func() (program, error)
}

var Subscriptions = func() map[string]Subscription {
	var entries map[string]Subscription
	Load("providers/subscriptions.json", &entries)
	for name, s := range entries {
		if Lookup(s.Protocol) == nil || s.Models == "" ||
			(s.Gateway == nil && (s.Device.ID == "" || s.Usage == "")) ||
			(s.Gateway != nil && len(s.Gateway.Reports) == 0) {
			panic("invalid subscription: " + name)
		}
		path := "providers/" + name + ".js"
		s.module = sync.OnceValues(func() (*Module, error) {
			p, err := compile(path, embedded(path)+"\n"+embedded("providers/subscription.js")+"\nreturn invoke;")
			return &Module{program: p}, err
		})
		if s.Gateway == nil {
			s.encoder = sync.OnceValues(func() (program, error) {
				return Lookup(s.Protocol).compile(embedded(path))
			})
		}
		entries[name] = s
	}
	return entries
}()

var SubscriptionNames = slices.Sorted(maps.Keys(Subscriptions))

func (s Subscription) Call(op, raw string) (string, error) {
	m, err := s.module()
	if err != nil {
		return "", err
	}
	return m.Call(op, raw)
}

func (p *Provider) Encoder(name string) (*Instance, error) {
	if s, ok := Subscriptions[name]; ok && s.encoder != nil && p.Name == s.Protocol {
		program, err := s.encoder()
		if err != nil {
			return nil, err
		}
		return program.New()
	}
	return p.New()
}
