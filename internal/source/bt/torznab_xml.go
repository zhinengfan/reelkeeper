package bt

import (
	"bytes"
	"encoding/xml"
	"io"
	"net/http"
	"strings"
	"time"
)

// Count tokens before encoding/xml skips unknown elements or builds slices.
type torznabXML struct {
	decoder              *xml.Decoder
	depth, items, tokens int
}

func (d *torznabXML) Token() (xml.Token, error) {
	tok, err := d.decoder.Token()
	if err != nil {
		return nil, err
	}
	d.tokens++
	switch v := tok.(type) {
	case xml.Directive:
		return nil, errIndexerResponse
	case xml.StartElement:
		d.depth++
		switch v.Name.Local {
		case "item":
			d.items++
		case "error":
			for _, attr := range v.Attr {
				if attr.Name.Local == "code" && (attr.Value == "100" || attr.Value == "101" || attr.Value == "102") {
					return nil, ErrUnauthorized
				}
			}
			return nil, errIndexerResponse
		}
	case xml.EndElement:
		d.depth--
	}
	if d.depth > 32 || d.items > maxSearchItems || d.tokens > 100000 {
		return nil, errResponseSize
	}
	return tok, nil
}

func decodeTorznab(data []byte, out any) error {
	d := xml.NewTokenDecoder(&torznabXML{decoder: xml.NewDecoder(bytes.NewReader(data))})
	if err := d.Decode(out); err != nil {
		if err == ErrUnauthorized || err == errResponseSize {
			return err
		}
		return errIndexerResponse
	}
	for {
		tok, err := d.Token()
		if err == io.EOF {
			return nil
		}
		if text, ok := tok.(xml.CharData); !ok || len(bytes.TrimSpace(text)) != 0 {
			return errIndexerResponse
		}
	}
}

type torznabFeed struct {
	XMLName xml.Name `xml:"rss"`
	Channel *struct {
		Title    string `xml:"title"`
		Response *struct {
			Offset int `xml:"offset,attr"`
			Total  int `xml:"total,attr"`
		} `xml:"response"`
		Items []torznabItem `xml:"item"`
	} `xml:"channel"`
}

type torznabItem struct {
	Title       string `xml:"title"`
	GUID        string `xml:"guid"`
	Link        string `xml:"link"`
	Indexer     string `xml:"jackettindexer"`
	PublishDate string `xml:"pubDate"`
	Size        int64  `xml:"size"`
	Enclosure   struct {
		URL    string `xml:"url,attr"`
		Length int64  `xml:"length,attr"`
	} `xml:"enclosure"`
	Attributes []struct {
		Name  string `xml:"name,attr"`
		Value string `xml:"value,attr"`
	} `xml:"attr"`
}

func (item torznabItem) release(channel string) Release {
	r := Release{
		GUID: strings.TrimSpace(item.GUID), Title: strings.TrimSpace(item.Title),
		Indexer: strings.TrimSpace(item.Indexer), Size: item.Size, Protocol: "torrent",
	}
	if r.Indexer == "" {
		r.Indexer = strings.TrimSpace(channel)
	}
	if r.Size == 0 {
		r.Size = item.Enclosure.Length
	}
	var categories []int
	for _, a := range item.Attributes {
		switch strings.ToLower(a.Name) {
		case "category":
			categories = append(categories, atoiSafe(a.Value))
		case "seeders":
			r.Seeders = atoiSafe(a.Value)
		case "size":
			if r.Size == 0 {
				r.Size = int64(atoiSafe(a.Value))
			}
		case "magneturl":
			if isMagnetURI(a.Value) {
				r.MagnetURL = strings.TrimSpace(a.Value)
			}
		}
	}
	r.MediaType = MediaTypeForCategories(categories)
	for _, link := range []string{strings.TrimSpace(item.Enclosure.URL), strings.TrimSpace(item.Link)} {
		if isMagnetURI(link) {
			if r.MagnetURL == "" {
				r.MagnetURL = link
			}
		} else if r.DownloadURL == "" {
			r.DownloadURL = link
		}
	}
	if r.MagnetURL == "" && isMagnetURI(r.GUID) {
		r.MagnetURL = r.GUID
	}
	if published, err := http.ParseTime(item.PublishDate); err == nil {
		r.PublishDate = published
	} else {
		r.PublishDate, _ = time.Parse(time.RFC1123Z, item.PublishDate)
	}
	return r
}
