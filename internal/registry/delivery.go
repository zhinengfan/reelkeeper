package registry

const (
	DeliveryTransfer = "transfer"
	DeliveryFetch    = "fetch"
)

type DeliveryStep struct {
	AttemptID     int64  `db:"attempt_id"`
	Phase         string `db:"phase"`
	State         string `db:"state"`
	Version       int64  `db:"version"`
	Checks        int    `db:"checks"`
	ReceiptRef    string `db:"receipt_ref" json:"-"`
	ReceiptSHA256 string `db:"receipt_sha256" json:"-"`
	UpdatedAt     int64  `db:"updated_at"`
}

const DeliveryBTFile = "bt_file"

func (a DownloadAttempt) IsDelivery() bool {
	return a.DownloaderKind == "pan" || a.DownloaderKind == DeliveryBTFile
}

func (a DownloadAttempt) Channel() string {
	if a.DownloaderKind == DeliveryBTFile {
		return "bt"
	}
	return a.DownloaderKind
}
