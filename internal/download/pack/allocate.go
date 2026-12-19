package pack

import (
	"maps"
	"strings"
)

// Offer contains only identified files eligible for this request. TotalFiles
// counts the entire manifest, including unselected files.
type Offer struct {
	Key        string
	Files      map[int]File
	Managed    bool
	Seeders    int
	TotalFiles int
}

// Allocate greedily covers remaining needs. It never changes the caller's maps.
func Allocate(needs []int, offers []Offer) map[int]string {
	left := map[int]bool{}
	for _, ep := range needs {
		if ep > 0 {
			left[ep] = true
		}
	}
	unique := uniqueOffers(offers)
	chosen := map[int]string{}
	for len(left) > 0 {
		var best choice
		for _, offer := range unique {
			c := choice{Offer: offer}
			for ep := range left {
				if f, ok := offer.Files[ep]; ok {
					c.count++
					c.bytes += f.Size
				}
			}
			if c.count > 0 && c.better(best) {
				best = c
			}
		}
		if best.count == 0 {
			break
		}
		for ep := range left {
			if _, ok := best.Files[ep]; ok {
				chosen[ep] = best.Key
				delete(left, ep)
			}
		}
	}
	return chosen
}

type choice struct {
	Offer
	count int
	bytes int64
}

func (c choice) better(other choice) bool {
	switch {
	case c.count != other.count:
		return c.count > other.count
	case c.Managed != other.Managed:
		return c.Managed
	case c.Seeders != other.Seeders:
		return c.Seeders > other.Seeders
	case c.bytes != other.bytes:
		return c.bytes < other.bytes
	case c.TotalFiles != other.TotalFiles:
		return c.TotalFiles < other.TotalFiles
	default:
		return c.Key < other.Key
	}
}

func uniqueOffers(offers []Offer) map[string]Offer {
	unique := map[string]Offer{}
	for _, o := range offers {
		if o.Key == "" || len(o.Files) == 0 {
			continue
		}
		key := o.Key
		if len(key) == 40 {
			key = strings.ToLower(key)
		}
		if prior, ok := unique[key]; ok {
			if prior.TotalFiles != o.TotalFiles || !maps.Equal(prior.Files, o.Files) {
				// Keep a tombstone so a third copy cannot revive a conflict.
				unique[key] = Offer{}
				continue
			}
			o.Key = min(o.Key, prior.Key)
			o.Managed = o.Managed || prior.Managed
			o.Seeders = max(o.Seeders, prior.Seeders)
		}
		unique[key] = o
	}
	return unique
}
