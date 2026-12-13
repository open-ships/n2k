// Package adapter implements the adapter for raw CAN bus frame endpoints.
//
// This package converts raw CAN bus frames (as produced by SocketCAN interfaces or
// CAN-to-USB gateways) into complete NMEA 2000 packets. It handles both single-frame
// messages (8 bytes or fewer of payload) and multi-frame "fast packet" messages that
// require assembly of multiple CAN frames into a single logical message.
//
// The processing pipeline is:
//
//	*can.Frame (raw CAN bus frame)
//	  -> NewPacketInfo() extracts PGN, source, priority, destination from CAN ID
//	  -> NewPacket() creates a Packet with candidate metadata looked up by PGN
//	  -> For fast packets: MultiBuilder assembles frames into a complete message
//	  -> Complete packet forwarded to PacketHandler
package adapter

import (
	"bytes"

	"github.com/brutella/can"

	"github.com/open-ships/n2k/internal/decoder"
	"github.com/open-ships/n2k/pgn"
)

// CANAdapter reads raw CAN bus frames and outputs complete NMEA 2000 Packets.
// It is the primary adapter implementation for systems that receive NMEA 2000 data
// via a CAN bus interface (e.g., SocketCAN on Linux, CAN-USB adapters).
type CANAdapter struct {
	// multi is the MultiBuilder instance that handles assembly of multi-frame fast packets.
	// It maintains in-progress sequences keyed by source ID, PGN, and sequence ID, and
	// marks packets as Complete when all frames have been received.
	multi *MultiBuilder

	// handler is the downstream consumer that receives complete packets.
	// Typically this is a pkt.PacketStruct that decodes the packet into a typed Go struct.
	handler PacketHandler
}

// PacketHandler is the interface for downstream consumers of complete Packets.
// Implementations receive fully assembled packets (both single-frame and multi-frame)
// that are ready for decoding into typed PGN structs.
type PacketHandler interface {
	// Decode receives a complete Packet for decoding.
	Decode(decoder.Packet)
}

// NewCANAdapter creates and returns a new CANAdapter with an initialized MultiBuilder
// for fast-packet assembly. Call SetOutput to register a PacketHandler before processing
// messages.
func NewCANAdapter() *CANAdapter {
	return &CANAdapter{
		multi: NewMultiBuilder(),
	}
}

// SetOutput registers the downstream PacketHandler that will receive complete packets.
// This must be called before HandleMessage to ensure packets are forwarded.
//
// Parameters:
//   - ph: The PacketHandler implementation to receive complete packets.
func (c *CANAdapter) SetOutput(ph PacketHandler) {
	c.handler = ph
}

// HandleMessage is the main entry point for processing incoming CAN bus frames.
// It accepts a *can.Frame, extracts the NMEA 2000 metadata from the CAN ID, creates
// a Packet, and processes it through the pipeline.
//
// Processing flow:
//  1. Extract PGN, source, priority, and destination from the 29-bit CAN ID.
//  2. Create a new Packet and look up candidate decoders.
//  3. If there are parse errors (e.g., unknown PGN), forward immediately as-is.
//  4. If the PGN is a fast-packet type, pass to MultiBuilder for assembly.
//     Otherwise, mark as Complete immediately (single-frame message).
//  5. Forward completed packets to the decoder for variant selection.
//
// Parameters:
//   - f: A *can.Frame from the brutella/can library.
func (c *CANAdapter) HandleMessage(f *can.Frame) {
	if f == nil {
		return
	}
	c.HandleMessageWithInfo(f, NewPacketInfo(f))
}

// HandleMessageWithInfo processes a frame using observation metadata supplied
// by the source Adapter rather than reconstructing its timestamp and identity.
func (c *CANAdapter) HandleMessageWithInfo(f *can.Frame, pInfo pgn.MessageInfo) {
	if f == nil || f.Length > 8 {
		return
	}

	packet := decoder.NewPacket(pInfo, f.Data[:f.Length])
	if packet.Fast {
		c.multi.Add(&packet)
		if !packet.Complete {
			return
		}
	} else {
		// Drivers may reuse their frame buffers immediately after this call.
		// Fast packets already own the bytes copied into their assembly buffer.
		packet.Data = bytes.Clone(packet.Data)
		packet.Complete = len(packet.ParseErrors) == 0
	}
	if c.handler != nil {
		c.handler.Decode(packet)
	}
}
