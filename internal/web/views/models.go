package views

import (
	"time"

	"freestage/internal/billing"
	"freestage/internal/live"
	"freestage/internal/store"
)

// --- Viewer pages --------------------------------------------------------------

type HomeData struct {
	Channels []ChannelCard
	Replays  []store.Broadcast
	Tiers    []store.Tier
}

type ChannelData struct {
	Channel  *store.Channel
	Status   live.Status
	CanWatch bool
	Chat     bool
	Replays  []store.Broadcast
	Tiers    []store.Tier // tiers that would unlock the channel
}

type ReplayData struct {
	Channel   *store.Channel
	Broadcast *store.Broadcast
	CanWatch  bool
	More      []store.Broadcast
	Durations []float64 // seconds of each recorded stretch, played in turn (0: unknown)
}

// BroadcastDownloadData lists the files of a broadcast recorded in parts.
type BroadcastDownloadData struct {
	Broadcast *store.Broadcast
	Parts     []DownloadPart
}

type DownloadPart struct {
	Start  time.Time
	Length time.Duration
	URL    string
}

type EmbedData struct {
	Channel  *store.Channel
	Status   live.Status
	CanWatch bool
}

type MembershipData struct {
	Tiers   []store.Tier
	Current *store.Membership
}

type AccountData struct {
	Memberships []store.Membership
	Now         time.Time
}

// --- Studio --------------------------------------------------------------------

type ChecklistItem struct {
	Done bool
	Text string
	Link string
}

// ChartBar is one day of egress, pre-scaled for an SVG bar chart (SVG
// geometry attributes, unlike style attributes, are allowed by the CSP).
type ChartBar struct {
	X, Y, H float64
	Label   string
}

type Chart struct {
	Bars  []ChartBar
	Max   string
	Total string
	W, H  float64
}

// LiveOverview is the part of the dashboard that refreshes itself.
type LiveOverview struct {
	Channels     []ChannelCard
	LiveChannels int
	Viewers      int
}

type DashboardData struct {
	LiveOverview
	Members    store.MemberStats
	Revenue    int64
	Month      store.Usage
	Egress     int64
	Budget     int64
	HardCap    bool
	Chart      Chart
	Broadcasts []store.Broadcast
	Payments   []store.Payment
	Notes      []store.Notification
	Checklist  []ChecklistItem
	Pending    int
}

// ChannelForm is the create/edit form for a channel.
type ChannelForm struct {
	Channel  *store.Channel // nil when creating
	Input    store.ChannelInput
	Tiers    []store.Tier
	Bitrates []int
	Error    string
}

// Ingest is what an encoder needs to publish to a channel.
type Ingest struct {
	RTMPServer string
	StreamKey  string // what goes in the encoder's "stream key" field
	SRT        string
	WHIP       string
	Secret     string
}

// ChannelStatus is the studio's live panel for one channel; it polls until
// the channel goes live.
type ChannelStatus struct {
	Channel *store.Channel
	Status  live.Status
	Blocked bool
}

type ChannelEditData struct {
	ChannelForm
	ChannelStatus
	Ingest     Ingest
	Broadcasts []store.Broadcast
	EmbedCode  string
}

type GoLiveData struct {
	Channel *store.Channel
	Ingest  Ingest
}

type BroadcastsData struct {
	Broadcasts []store.Broadcast
	Page       int
	More       bool
	Storage    *Storage // nil unless FREESTAGE_RECORDINGS_DIR is set
}

// Storage is the recordings folder's size, its cap and the disk's free space.
type Storage struct {
	Used, Max, Free int64
	Err             string
}

type TiersData struct {
	Tiers    []store.Tier
	Payments bool
}

type TierData struct {
	Tier     *store.Tier // nil when creating
	Input    billing.TierInput
	Payments bool
	Currency string
	Error    string
}

type MembersData struct {
	MemberResults
	Stats store.MemberStats
	Total int
}

// MemberResults is the searchable part of the members page.
type MemberResults struct {
	Rows  []store.UserRow
	Q     string
	Staff bool
	// Private: the viewer is an admin, so email addresses show and are searchable.
	Private bool
	Page    int
	More    bool
}

type MemberData struct {
	// Private: the viewer is an admin and sees the email address and amounts.
	Private     bool
	Member      *store.User
	Memberships []store.Membership
	Tiers       []store.Tier
	Roles       []string
	Now         time.Time
}

type SettingsData struct {
	CanChangeCurrency bool
	Currencies        []string
	Stripe            bool
	Webhook           WebhookInfo
	SMTP              bool
	MediaMTXError     string
	Budget            int64
	HardCap           bool
	Retention         int
	MaxChannels       int

	// Payments panel.
	IsOwner          bool
	StripeEnv        bool   // STRIPE_SECRET_KEY is set, which wins over the studio
	StripeAccount    string // of the key in use, once checked
	StripeLive       bool
	StripeSaved      bool // a key was saved in the studio
	StripeUnreadable bool // …and can't be decrypted any more
	SwitchPending    bool
	ConfirmSwitch    bool   // the key just entered is for another account or mode
	KeyError         string // why the key just entered was refused
	Resync           billing.ResyncResult
}

// WebhookInfo describes how Stripe events reach the site.
type WebhookInfo struct {
	URL        string
	Events     []string
	Manual     bool
	EndpointID string
	Err        string
}

type ActivityData struct {
	Notes []store.Notification
	Log   []store.AuditEntry
}
