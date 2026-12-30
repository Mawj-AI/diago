// SPDX-License-Identifier: MPL-2.0
// SPDX-FileCopyrightText: Copyright (c) 2024, Emir Aganovic

package diago

import (
	"context"
	"crypto/tls"
	"testing"
	"time"

	"github.com/emiago/diago/testdata"
	"github.com/emiago/sipgo"
	"github.com/emiago/sipgo/sip"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func tlsTransport(port int) Transport {
	return Transport{
		Transport:    "tls",
		BindHost:     "127.0.0.1",
		BindPort:     port,
		ExternalHost: "localhost",
		TLSConf:      testdata.ServerTLSConfig(),
	}
}

func tlsUA(t *testing.T) *sipgo.UserAgent {
	ua, err := sipgo.NewUA(sipgo.WithUserAgenTLSConfig(&tls.Config{InsecureSkipVerify: true}))
	require.NoError(t, err)
	t.Cleanup(func() { ua.Close() })

	return ua
}

func TestDiagoContactSchemeOutbound(t *testing.T) {
	noSIPS := tlsTransport(15061)
	noSIPS.TLSURINoSIPS = true

	sameHost := tlsTransport(15061)
	sameHost.ExternalHost = ""

	udp := Transport{Transport: "udp", BindHost: "127.0.0.1", BindPort: 15060, ExternalHost: "localhost"}

	tests := []struct {
		name            string
		tran            Transport
		recipientScheme string
		want            string
	}{
		{"sip over tls", tlsTransport(15061), "sip", "sip:caller@localhost:15061;transport=tls"},
		{"no scheme over tls", tlsTransport(15061), "", "sip:caller@localhost:15061;transport=tls"},
		{"sip over tls, one transport param", sameHost, "sip", "sip:caller@127.0.0.1:15061;transport=tls"},
		{"sips over tls", tlsTransport(15061), "sips", "sips:caller@localhost:15061"},
		{"sips over tls without SIPS", noSIPS, "sips", "sip:caller@localhost:15061"},
		{"sip over udp", udp, "sip", "sip:caller@localhost:15060"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			invites := make(chan *sip.Request, 1)
			dg := testDiagoClient(t, func(req *sip.Request) *sip.Response {
				invites <- req
				return sip.NewResponseFromRequest(req, 500, "", nil)
			}, WithTransport(tt.tran))

			dialog, err := dg.NewDialog(sip.Uri{Scheme: tt.recipientScheme, User: "alice", Host: "localhost"}, NewDialogOptions{Transport: tt.tran.Transport})
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, dialog.Close()) })

			dialog.UA.ContactHDR.Address.User = "caller"
			_, err = dialog.Invite(context.Background(), InviteClientOptions{})
			require.Error(t, err)

			assert.Equal(t, tt.want, (<-invites).Contact().Address.String())
		})
	}
}

func TestIntegrationDiagoContactSchemeInbound(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	dg := NewDiago(tlsUA(t), WithTransport(tlsTransport(15161)))
	require.NoError(t, dg.ServeBackground(ctx, func(d *DialogServerSession) {
		assert.NoError(t, d.Respond(sip.StatusBusyHere, "Busy Here", nil))
	}))

	client, err := sipgo.NewClient(tlsUA(t), sipgo.WithClientHostname("127.0.0.1"))
	require.NoError(t, err)

	const (
		ourSIP  = "sip:callee@localhost:15161;transport=tls"
		ourSIPS = "sips:callee@localhost:15161"
	)

	tests := []struct {
		name            string
		recipientScheme string
		recordRoutes    []string
		contactScheme   string
		want            string
	}{
		{"sip", "sip", nil, "sip", ourSIP},
		{"sips Request-URI", "sips", nil, "sip", ourSIPS},
		{"sips Contact", "sip", nil, "sips", ourSIPS},
		{"sips top Record-Route", "sip", []string{"<sips:proxy.example.com;lr>", "<sip:edge.example.com;lr>"}, "sip", ourSIPS},
		{"sip top Record-Route before a sips Contact", "sip", []string{"<sip:proxy.example.com;lr>", "<sips:edge.example.com;lr>"}, "sips", ourSIP},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := sip.NewRequest(sip.INVITE, sip.Uri{Scheme: tt.recipientScheme, User: "alice", Host: "127.0.0.1", Port: 15161})
			req.SetTransport("TLS")
			req.AppendHeader(&sip.ContactHeader{Address: sip.Uri{Scheme: tt.contactScheme, User: "bob", Host: "127.0.0.1", Port: 15162}})
			for _, route := range tt.recordRoutes {
				req.AppendHeader(sip.NewHeader("Record-Route", route))
			}

			res, err := client.Do(ctx, req)
			require.NoError(t, err)
			require.Equal(t, sip.StatusBusyHere, res.StatusCode)
			require.NotNil(t, res.Contact())

			ours := res.Contact().Address
			ours.User = "callee"
			assert.Equal(t, tt.want, ours.String())
		})
	}
}
