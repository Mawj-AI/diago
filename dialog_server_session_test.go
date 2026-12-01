// SPDX-License-Identifier: MPL-2.0
// SPDX-FileCopyrightText: Copyright (c) 2024, Emir Aganovic

package diago

import (
	"bytes"
	"context"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/emiago/diago/media"
	"github.com/emiago/diago/media/sdp"
	"github.com/emiago/sipgo"
	"github.com/emiago/sipgo/sip"
	"github.com/pion/rtp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIntegrationDialogServerEarlyMedia(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var dialer *Diago
	{
		ua, _ := sipgo.NewUA(sipgo.WithUserAgent("server"))
		defer ua.Close()

		dg := NewDiago(ua, WithTransport(
			Transport{
				Transport: "udp",
				BindHost:  "127.0.0.1",
				BindPort:  15020,
			},
		))

		// Run listener to accepte reinvites, but it should not receive any request
		err := dg.ServeBackground(ctx, nil)
		require.NoError(t, err)

		dialer = dg
	}

	ua, _ := sipgo.NewUA()
	defer ua.Close()

	dg := NewDiago(ua, WithTransport(
		Transport{
			Transport: "udp",
			BindHost:  "127.0.0.1",
			BindPort:  15010,
		},
	))

	waitDialog := make(chan *DialogServerSession)
	err := dg.ServeBackground(ctx, func(d *DialogServerSession) {
		t.Log("Call received")
		waitDialog <- d
		<-d.Context().Done()
	})
	require.NoError(t, err)

	allResponses := []sip.Response{}
	wg := sync.WaitGroup{}
	wg.Add(1)
	go func() {
		defer wg.Done()
		dialog, med, err := dialer.Invite(ctx, sip.Uri{User: "dialer", Host: "127.0.0.1", Port: 15010}, InviteOptions{
			OnResponse: func(res *sip.Response) error {
				t.Log("Received resp", res.StatusCode)
				allResponses = append(allResponses, *res.Clone())
				return nil
			},
		})
		if err != nil {
			t.Log("Failed to dial", err)
			return
		}
		defer dialog.Close()
		defer med.Close()
		<-dialog.Context().Done()
		t.Log("Dialog done")
	}()

	d := <-waitDialog

	earlyMed, err := d.ProgressMedia(ProgressMediaOptions{})
	require.NoError(t, err)
	defer earlyMed.Close()

	// It is valid to also send 180
	time.Sleep(500 * time.Millisecond)
	require.NoError(t, d.Ringing())

	// We can play some file ringtone
	playback, err := earlyMed.PlaybackCreate()
	require.NoError(t, err)
	_, err = playback.PlayFile("testdata/files/demo-echodone.wav")
	require.NoError(t, err)

	// We can now answer
	require.NoError(t, d.AnswerEarlyMedia(earlyMed, AnswerOptions{}))

	playback, err = earlyMed.PlaybackCreate()
	require.NoError(t, err)
	_, err = playback.PlayFile("testdata/files/demo-echodone.wav")
	require.NoError(t, err)
	d.Hangup(context.TODO())

	wg.Wait()
	require.Len(t, allResponses, 3)
	assert.Equal(t, 183, allResponses[0].StatusCode)
	assert.Equal(t, 180, allResponses[1].StatusCode)
	assert.Equal(t, 200, allResponses[2].StatusCode)
}

func TestIntegrationDialogServerReinvite(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	{
		ua, _ := sipgo.NewUA(sipgo.WithUserAgent("server"))
		defer ua.Close()

		dg := NewDiago(ua, WithTransport(
			Transport{
				Transport: "udp",
				BindHost:  "127.0.0.1",
				BindPort:  15070,
			},
		))

		// Run listener to accepte reinvites, but it should not receive any request
		err := dg.ServeBackground(ctx, nil)
		require.NoError(t, err)

		go func() {
			dialog, _, err := dg.Invite(ctx, sip.Uri{User: "dialer", Host: "127.0.0.1", Port: 15060}, InviteOptions{})
			require.NoError(t, err)
			<-dialog.Context().Done()
			t.Log("Dialog done")
		}()
	}

	ua, _ := sipgo.NewUA()
	defer ua.Close()

	dg := NewDiago(ua, WithTransport(
		Transport{
			Transport: "udp",
			BindHost:  "127.0.0.1",
			BindPort:  15060,
		},
	))

	waitDialog := make(chan *DialogServerSession)
	err := dg.ServeBackground(ctx, func(d *DialogServerSession) {
		t.Log("Call received")
		waitDialog <- d
		<-d.Context().Done()
	})
	require.NoError(t, err)
	d := <-waitDialog

	_, err = d.Answer(AnswerOptions{})
	require.NoError(t, err)
	err = d.ReInvite(d.Context())
	require.NoError(t, err)

	d.Hangup(context.TODO())
}

// A peer in LocalNetworks gets our bind address in the answer's Contact
// and SDP, not the external ones, so it never reaches us through a NAT.
func TestIntegrationDialogServerLocalNetworks(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ua, _ := sipgo.NewUA(sipgo.WithUserAgent("uas"))
	defer func() { _ = ua.Close() }()

	uas := NewDiago(ua, WithTransport(Transport{
		Transport:       "udp",
		BindHost:        "127.0.0.1",
		BindPort:        0,
		ExternalHost:    "203.0.113.10",
		MediaExternalIP: net.IPv4(203, 0, 113, 10),
		LocalNetworks:   []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")},
	}))
	err := uas.ServeBackground(ctx, func(d *DialogServerSession) {
		if _, err := d.Answer(AnswerOptions{}); err != nil {
			return
		}
		<-d.Context().Done()
	})
	require.NoError(t, err)
	port := uas.transports[0].BindPort
	require.NotZero(t, port)

	peerUA, _ := sipgo.NewUA(sipgo.WithUserAgent("peer"))
	defer func() { _ = peerUA.Close() }()
	peer := newDialer(peerUA)
	err = peer.ServeBackground(ctx, func(*DialogServerSession) {})
	require.NoError(t, err)

	dialog, _, err := peer.Invite(ctx, sip.Uri{User: "service", Host: "127.0.0.1", Port: port}, InviteOptions{})
	require.NoError(t, err)
	defer func() { _ = dialog.Close() }()

	res := dialog.InviteResponse
	require.NotNil(t, res.Contact())
	assert.Equal(t, net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), res.Contact().Address.HostPort())
	assert.Contains(t, string(res.Body()), "c=IN IP4 127.0.0.1")
	assert.NotContains(t, string(res.Body()), "203.0.113.10")
	require.NoError(t, dialog.Hangup(ctx))
}

func TestIntegrationDialogServerHoldUnholdKeepsAudio(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	newDiago := func(port int) *Diago {
		ua, _ := sipgo.NewUA()
		t.Cleanup(func() { ua.Close() })
		return NewDiago(ua, WithTransport(Transport{Transport: "udp", BindHost: "127.0.0.1", BindPort: port}))
	}

	answered := make(chan *DialogServerSession, 1)
	uas := newDiago(15077)
	err := uas.ServeBackground(ctx, func(d *DialogServerSession) {
		med, err := d.Answer(AnswerOptions{})
		if err != nil {
			t.Error(err)
			return
		}
		defer med.Close()
		answered <- d
		med.Echo()
	})
	require.NoError(t, err)

	uac := newDiago(15067)
	require.NoError(t, uac.ServeBackground(ctx, func(*DialogServerSession) {}))
	dialog, med, err := uac.Invite(ctx, sip.Uri{User: "echo", Host: "127.0.0.1", Port: 15077}, InviteOptions{})
	require.NoError(t, err)
	defer med.Close()
	uasDialog := <-answered

	reader, err := med.AudioReader()
	require.NoError(t, err)
	writer, err := med.AudioWriter()
	require.NoError(t, err)
	echoed := make(chan []byte, 16)
	go func() {
		buf := make([]byte, 160)
		for {
			n, err := reader.Read(buf)
			if err != nil {
				return
			}
			if n > 0 {
				echoed <- bytes.Clone(buf[:n])
			}
		}
	}()
	// Audio flows as on a call, a frame every 20ms: one can be lost while a session swaps
	value := byte(0)
	echoes := func() {
		t.Helper()
		value++
		frame := bytes.Repeat([]byte{value}, 160)
		tick := time.NewTicker(20 * time.Millisecond)
		defer tick.Stop()
		timeout := time.After(3 * time.Second)
		for {
			_, err := writer.Write(frame)
			require.NoError(t, err)
			select {
			case got := <-echoed:
				if bytes.Equal(got, frame) {
					return
				}
			case <-tick.C:
			case <-timeout:
				t.Fatal("no echo")
			}
		}
	}
	echoes()

	// The held side sends nothing, so the holder's reader waits through both swaps
	require.NoError(t, uasDialog.Hold(ctx))
	require.NoError(t, uasDialog.Unhold(ctx))
	echoes()

	require.NoError(t, dialog.Hangup(ctx))
}

func TestIntegrationDialogServerPeerCodecPruneReinvite(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ua, _ := sipgo.NewUA(sipgo.WithUserAgent("uas"))
	defer ua.Close()

	uas := NewDiago(ua, WithTransport(Transport{
		Transport:       "udp",
		BindHost:        "127.0.0.1",
		BindPort:        0,
		MediaExternalIP: net.IPv4(203, 0, 113, 10),
	}))
	type answerResult struct {
		dialog *DialogServerSession
		err    error
	}
	answerCh := make(chan answerResult, 1)
	err := uas.ServeBackground(ctx, func(d *DialogServerSession) {
		// This is the reported role: the peer sends the initial INVITE and
		// Diago answers it as the UAS. RTP NAT must not change the SIP flow.
		med, err := d.Answer(AnswerOptions{
			RTPNAT:        media.RTPNATSymetric,
			OnMediaUpdate: func(*DialogMedia) {},
		})
		if err != nil {
			answerCh <- answerResult{err: err}
			return
		}
		reader, err := med.AudioReader()
		answerCh <- answerResult{dialog: d, err: err}
		if err != nil {
			return
		}
		go func() {
			_, _ = reader.Read(make([]byte, 160))
		}()
		<-d.Context().Done()
	})
	require.NoError(t, err)
	require.NotZero(t, uas.transports[0].BindPort)

	peerUA, _ := sipgo.NewUA(sipgo.WithUserAgent("peer"))
	defer peerUA.Close()
	peer := newDialer(peerUA)
	err = peer.ServeBackground(ctx, func(*DialogServerSession) {})
	require.NoError(t, err)

	dialog, peerMedia, err := peer.Invite(ctx, sip.Uri{User: "service", Host: "127.0.0.1", Port: uas.transports[0].BindPort}, InviteOptions{})
	require.NoError(t, err)
	defer dialog.Close()
	answer := <-answerCh
	require.NoError(t, answer.err)
	require.NotNil(t, answer.dialog)
	require.Eventually(t, func() bool {
		return answer.dialog.LoadState() == sip.DialogStateConfirmed
	}, time.Second, 10*time.Millisecond)
	require.Contains(t, string(dialog.InviteRequest.Body()), " 0 8 101")

	// The initial peer offer contains PCMU, PCMA and telephone-event. The
	// post-answer offer intentionally prunes PCMA, matching the SBC behavior.
	prunedMedia := peerMedia.MediaSession().Fork()
	prunedMedia.Codecs = []media.Codec{
		media.CodecAudioUlaw,
		media.CodecTelephoneEvent8000,
	}
	prunedOffer := prunedMedia.LocalSDP(false)
	require.Contains(t, string(prunedOffer), " 0 101")
	require.NotContains(t, string(prunedOffer), " 0 8 101")
	reinvite := sip.NewRequest(sip.INVITE, dialog.RemoteContact().Address)
	reinvite.AppendHeader(dialog.InviteRequest.Contact())
	reinvite.AppendHeader(sip.NewHeader("Content-Type", "application/sdp"))
	reinvite.SetBody(prunedOffer)

	reinviteCtx, cancelReinvite := context.WithTimeout(ctx, 3*time.Second)
	defer cancelReinvite()
	res, err := dialog.Do(reinviteCtx, reinvite)
	require.NoError(t, err)
	require.Equal(t, sip.StatusOK, res.StatusCode)
	require.NotNil(t, res.Contact())
	contentType := res.ContentType()
	require.NotNil(t, contentType)
	require.Equal(t, "application/sdp", contentType.Value())
	require.NotEmpty(t, res.Body())
	require.Contains(t, string(res.Body()), "c=IN IP4 203.0.113.10")
	require.NotContains(t, string(res.Body()), "c=IN IP4 127.0.0.1")

	// Complete the re-INVITE transaction from the peer/UAC side.
	ack := sip.NewRequest(sip.ACK, res.Contact().Address)
	require.NoError(t, dialog.WriteRequest(ack))
	dialog.Hangup(ctx)
}

func TestIntegrationDialogServerRefer(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var dialer *Diago
	{
		ua, _ := sipgo.NewUA(sipgo.WithUserAgent("dialer"))
		defer ua.Close()

		dg := NewDiago(ua, WithTransport(
			Transport{
				Transport: "udp",
				BindHost:  "127.0.0.1",
				BindPort:  15071,
				ID:        "udp",
			},
		))

		// Run listener to accepte reinvites, but it should not receive any request
		err := dg.ServeBackground(ctx, nil)
		require.NoError(t, err)
		dialer = dg
	}

	dialCall := func() {
		dialog, err := dialer.NewDialog(sip.Uri{User: "dialer", Host: "127.0.0.1", Port: 15070}, NewDialogOptions{})
		require.NoError(t, err)

		go func() {
			_, err := dialog.Invite(ctx, InviteClientOptions{
				OnRefer: func(referDialog *DialogClientSession) error {
					// referDialog.
					if _, err := referDialog.Invite(ctx, InviteClientOptions{}); err != nil {
						return err
					}
					if err := referDialog.Ack(ctx); err != nil {
						return err
					}

					return referDialog.Hangup(ctx)
				},
			})
			require.NoError(t, err)

			dialog.Ack(ctx)
			<-dialog.Context().Done()
			t.Log("Dialog done")
		}()
	}

	// UAS that accepts REFER
	// waitReferDialog := make(chan *DialogServerSession)
	{
		ua, _ := sipgo.NewUA()
		defer ua.Close()

		dg := NewDiago(ua, WithTransport(
			Transport{
				Transport: "udp",
				BindHost:  "127.0.0.1",
				BindPort:  15072,
			},
		))

		err := dg.ServeBackground(ctx, func(d *DialogServerSession) {
			t.Log("Call INVITE due to REFER received")
			// waitReferDialog <- d
			switch d.ToUser() {
			case "busy":
				d.Respond(sip.StatusBusyHere, "Busy Here", nil)
				return
			case "noanswer":
				d.Ringing()
				return
			default:
				_, _ = d.Answer(AnswerOptions{})
			}

			<-d.Context().Done()
		})
		require.NoError(t, err)
	}

	ua, _ := sipgo.NewUA()
	defer ua.Close()

	dg := NewDiago(ua, WithTransport(
		Transport{
			Transport: "udp",
			BindHost:  "127.0.0.1",
			BindPort:  15070,
		},
	))

	waitDialog := make(chan *DialogServerSession)
	err := dg.ServeBackground(ctx, func(d *DialogServerSession) {
		t.Log("Call received")
		waitDialog <- d
		<-d.Context().Done()
	})
	require.NoError(t, err)

	t.Run("Successfull", func(t *testing.T) {
		dialCall()
		d := <-waitDialog
		defer d.Hangup(ctx)

		_, err = d.Answer(AnswerOptions{})
		require.NoError(t, err)

		referState := make(chan int)
		err = d.ReferOptions(d.Context(), sip.Uri{Host: "127.0.0.1", Port: 15072}, ReferServerOptions{
			OnNotify: func(statusCode int) {
				referState <- statusCode
			},
		})
		require.NoError(t, err)

		assert.Equal(t, 100, <-referState)
		assert.Equal(t, 200, <-referState)
	})

	t.Run("UnreachableRefer", func(t *testing.T) {
		dialCall()
		d := <-waitDialog
		defer d.Hangup(ctx)

		_, err = d.Answer(AnswerOptions{})
		require.NoError(t, err)

		referState := make(chan int)
		err = d.ReferOptions(d.Context(), sip.Uri{User: "noanswer", Host: "127.0.0.1", Port: 15072}, ReferServerOptions{
			OnNotify: func(statusCode int) {
				referState <- statusCode
			},
		})
		require.NoError(t, err)

		assert.Equal(t, 100, <-referState)
		assert.Equal(t, sip.StatusTemporarilyUnavailable, <-referState)
	})

	t.Run("BusyRefer", func(t *testing.T) {
		dialCall()
		d := <-waitDialog
		defer d.Hangup(ctx)

		_, err = d.Answer(AnswerOptions{})
		require.NoError(t, err)

		referState := make(chan int)
		err = d.ReferOptions(d.Context(), sip.Uri{User: "busy", Host: "127.0.0.1", Port: 15072}, ReferServerOptions{
			OnNotify: func(statusCode int) {
				referState <- statusCode
			},
		})
		require.NoError(t, err)

		assert.Equal(t, 100, <-referState)
		assert.Equal(t, sip.StatusBusyHere, <-referState)
	})
}

func TestIntegrationDialogServerPlayback(t *testing.T) {
	rtpBuf := newRTPWriterBuffer()
	med := &DialogMedia{
		mediaSession:    &media.MediaSession{Codecs: []media.Codec{media.CodecAudioUlaw}},
		RTPPacketWriter: media.NewRTPPacketWriter(rtpBuf, media.CodecAudioUlaw),
	}
	// dialog := &DialogServerSession{
	// 	media: med,
	// }

	playback, err := med.PlaybackCreate()
	require.NoError(t, err)

	initTS := med.RTPPacketWriter.InitTimestamp()
	_, err = playback.PlayFile("testdata/files/demo-echodone.wav")
	require.NoError(t, err)
	diffTS := med.RTPPacketWriter.PacketHeader.Timestamp - initTS
	assert.Greater(t, diffTS, uint32(1000))

	time.Sleep(100 * time.Millisecond) // 4 frames
	initTS = med.RTPPacketWriter.InitTimestamp()
	_, err = playback.PlayFile("testdata/files/demo-echodone.wav")
	require.NoError(t, err)
	diffTS2 := med.RTPPacketWriter.PacketHeader.Timestamp - initTS
	t.Log(initTS, diffTS2)

	// Timestamp should be offset more than previous diff by Sleep
	assert.Greater(t, diffTS2, diffTS+5*media.CodecAudioUlaw.SampleTimestamp())
}

func TestIntegrationDialogServerAnswerLate(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ua, _ := sipgo.NewUA()
	defer ua.Close()

	dg := NewDiago(ua, WithTransport(Transport{Transport: "udp", BindHost: "127.0.0.1", BindPort: 15078}))

	type answered struct {
		med *DialogMedia
		err error
	}
	results := make(chan answered, 1)
	err := dg.ServeBackground(ctx, func(d *DialogServerSession) {
		med, err := d.AnswerLateOptions(AnswerOptions{Codecs: []media.Codec{media.CodecAudioAlaw, media.CodecAudioUlaw}})
		results <- answered{med, err}
		<-d.Context().Done()
	})
	require.NoError(t, err)

	// Caller sends INVITE without SDP and answers offer from 200 in ACK
	invite := func(t *testing.T, ackSDP func(offer []byte) []byte) *sipgo.DialogClientSession {
		cua, _ := sipgo.NewUA()
		t.Cleanup(func() { cua.Close() })
		client, err := sipgo.NewClient(cua, sipgo.WithClientHostname("127.0.0.1"))
		require.NoError(t, err)

		contact := sip.ContactHeader{Address: sip.Uri{User: "caller", Host: "127.0.0.1", Port: 15079}}
		dialogUA := sipgo.DialogUA{Client: client, ContactHDR: contact}

		dialog, err := dialogUA.Invite(ctx, sip.Uri{User: "late", Host: "127.0.0.1", Port: 15078}, nil)
		require.NoError(t, err)
		t.Cleanup(func() { dialog.Close() })

		// Server must be able to terminate dialog with BYE
		srv, err := sipgo.NewServer(cua)
		require.NoError(t, err)
		srv.OnBye(func(req *sip.Request, tx sip.ServerTransaction) {
			dialog.ReadBye(req, tx)
		})
		srvReady := make(chan struct{})
		srvCtx, srvCancel := context.WithCancel(context.WithValue(ctx, sipgo.ListenReadyCtxKey, sipgo.ListenReadyCtxValue(srvReady)))
		t.Cleanup(srvCancel)
		go srv.ListenAndServe(srvCtx, "udp", "127.0.0.1:15079")
		<-srvReady

		require.NoError(t, dialog.WaitAnswer(ctx, sipgo.AnswerOptions{}))

		offer := dialog.InviteResponse.Body()
		require.NotEmpty(t, offer)

		ack := sip.NewRequest(sip.ACK, dialog.InviteResponse.Contact().Address)
		if body := ackSDP(offer); body != nil {
			ack.AppendHeader(sip.NewHeader("Content-Type", "application/sdp"))
			ack.SetBody(body)
		}
		require.NoError(t, dialog.WriteAck(ctx, ack))
		return dialog
	}

	newSession := func(t *testing.T, codec media.Codec) *media.MediaSession {
		sess := &media.MediaSession{
			Codecs: []media.Codec{codec},
			Laddr:  net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)},
			Mode:   sdp.ModeSendrecv,
		}
		require.NoError(t, sess.Init())
		t.Cleanup(func() { sess.Close() })
		return sess
	}

	requireTerminated := func(t *testing.T, dialog *sipgo.DialogClientSession) {
		select {
		case <-dialog.Context().Done():
		case <-time.After(3 * time.Second):
			t.Fatal("dialog not terminated")
		}
	}

	t.Run("AnswerInAck", func(t *testing.T) {
		sess := newSession(t, media.CodecAudioUlaw)
		invite(t, func(offer []byte) []byte {
			require.NoError(t, sess.RemoteSDP(offer, false))
			return sess.LocalSDP(true)
		})

		res := <-results
		require.NoError(t, res.err)
		defer res.med.Close()

		msess := res.med.MediaSession()
		assert.Equal(t, sess.Laddr.Port, msess.Raddr.Port)
		assert.Equal(t, media.CodecAudioUlaw.Name, media.CodecAudioFromSession(msess).Name)

		// Media must flow after negotiation
		w, err := res.med.AudioWriter()
		require.NoError(t, err)
		_, err = w.Write(make([]byte, 160))
		require.NoError(t, err)

		pkt := rtp.Packet{}
		_, err = sess.ReadRTP(make([]byte, media.RTPBufSize), &pkt)
		require.NoError(t, err)
		assert.Equal(t, media.CodecAudioUlaw.PayloadType, pkt.PayloadType)
	})

	t.Run("NoCommonCodecInAck", func(t *testing.T) {
		sess := newSession(t, media.CodecAudioOpus)
		dialog := invite(t, func(offer []byte) []byte { return sess.LocalSDP(false) })

		res := <-results
		require.Error(t, res.err)
		requireTerminated(t, dialog)
	})

	t.Run("NoAnswerInAck", func(t *testing.T) {
		dialog := invite(t, func(offer []byte) []byte { return nil })

		res := <-results
		require.Error(t, res.err)
		requireTerminated(t, dialog)
	})
}
