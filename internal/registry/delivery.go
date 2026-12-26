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
