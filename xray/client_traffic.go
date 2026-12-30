package xray

// v56-perinbound: client traffic is tracked per (inbound, email), not
// per email globally. The same email may live on several inbounds (e.g.
// one subscription client on SSR + CDN + two REALITY inbounds); the old
// single-column UNIQUE on email forced all of its traffic into ONE row,
// so the panel showed the cross-inbound total under whichever inbound
// the row happened to belong to, and no inbound total could ever equal
// the sum of its clients. The composite unique index below makes one
// row per (inbound, email) pair, so each inbound's total is exactly the
// sum of its own client rows. The per-email grand total is the sum
// across that email's rows (see GetClientTrafficByEmail).
type ClientTraffic struct {
	Id         int    `json:"id" form:"id" gorm:"primaryKey;autoIncrement"`
	InboundId  int    `json:"inboundId" form:"inboundId" gorm:"uniqueIndex:idx_ct_inbound_email"`
	Enable     bool   `json:"enable" form:"enable"`
	Email      string `json:"email" form:"email" gorm:"uniqueIndex:idx_ct_inbound_email"`
	Up         int64  `json:"up" form:"up"`
	Down       int64  `json:"down" form:"down"`
	AllTime    int64  `json:"allTime" form:"allTime"`
	ExpiryTime int64  `json:"expiryTime" form:"expiryTime"`
	Total      int64  `json:"total" form:"total"`
	Reset      int    `json:"reset" form:"reset" gorm:"default:0"`
	LastOnline int64  `json:"lastOnline" form:"lastOnline" gorm:"default:0"`
	// v12-clientdaily: per-client daily auto-reset (Beijing 00:00).
	// Default OFF; existing rows have 0/empty, so upgrade changes no
	// behaviour. Stored on the client_traffics row (not the settings
	// client JSON), so client/inbound edits never wipe it:
	// UpdateClientStat only updates listed fields, and
	// updateClientTraffics only deletes rows for removed emails.
	DailyReset         bool   `json:"dailyReset" form:"dailyReset" gorm:"default:0"`
	DailyResetLastDate string `json:"dailyResetLastDate" form:"dailyResetLastDate" gorm:"column:daily_reset_last_date"`
	// v57-monthly: per-client monthly auto-reset (Beijing 00:00 on the 1st).
	// Same shape as the daily flag: default OFF, stored on the
	// client_traffics row so client/inbound edits never wipe it.
	// MonthlyResetLastDate stores "2006-01" (the last month reset).
	MonthlyReset         bool   `json:"monthlyReset" form:"monthlyReset" gorm:"default:0"`
	// apex86: set when the user toggles the client OFF in the panel
	// (UpdateClientStat). Daily/monthly/all resets and expiry renewal
	// must never re-enable a manually disabled client; only the panel
	// toggle (or an explicit single-client traffic reset) clears it.
	// Auto-disable (over quota / expired) leaves it 0 so resets can
	// restore those clients as before.
	ManualDisabled bool `json:"manualDisabled" form:"manualDisabled" gorm:"default:0"`
	MonthlyResetLastDate string `json:"monthlyResetLastDate" form:"monthlyResetLastDate" gorm:"column:monthly_reset_last_date"`
}
