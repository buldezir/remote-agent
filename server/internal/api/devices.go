package api

import (
	"context"
	"time"

	"remote-agent/internal/model"
	"remote-agent/internal/netinfo"
)

// pairingLink makes a new pairing code and the link `rad pair` would print
// for it, so that a paired client can pair another device, such as a phone
// that scans the code off the Mac's screen. It gives a device no more than
// it has: a paired device can already open a shell here and run `rad pair`.
func (s *Server) pairingLink(ctx context.Context) (model.PairingLink, error) {
	if s.PairURLs == nil {
		return model.PairingLink{}, &methodError{"unavailable", "this rad doesn't make pairing links"}
	}
	urls := s.PairURLs()
	if len(urls) == 0 {
		return model.PairingLink{}, &methodError{"unavailable", "rad has no address to offer; set pair_urls in its config"}
	}
	expires := time.Now().Add(PairingTTL).UTC().Truncate(time.Second)
	code, err := s.st.CreatePairingCode(ctx, PairingTTL)
	if err != nil {
		return model.PairingLink{}, err
	}
	return model.PairingLink{
		Link: netinfo.PairingLink(s.name, code, urls), Name: s.name, Code: code, URLs: urls, ExpiresAt: expires,
	}, nil
}

func (s *Server) deviceList(ctx context.Context, current string) (model.DeviceList, error) {
	ds, err := s.st.Devices(ctx)
	if err != nil {
		return model.DeviceList{}, err
	}
	out := model.DeviceList{Devices: make([]model.Device, 0, len(ds))}
	for _, d := range ds {
		out.Devices = append(out.Devices, model.Device{
			ID: d.ID, Name: d.Name, CreatedAt: d.CreatedAt, LastSeenAt: d.LastSeenAt, Current: d.ID == current,
		})
	}
	return out, nil
}

// revokeDevice revokes a device's token by its whole id. Its connections
// close within revalidateEach, as after `rad devices revoke`.
func (s *Server) revokeDevice(ctx context.Context, id string) error {
	ds, err := s.st.Devices(ctx)
	if err != nil {
		return err
	}
	for _, d := range ds {
		if d.ID == id {
			_, err := s.st.DeleteDevice(ctx, id)
			return err
		}
	}
	return &methodError{"not_found", "no such device"}
}
