package mail

import (
	"fmt"
	"strings"
)

// Message is a rendered email. Mail is plain text: it renders everywhere,
// passes spam filters, and nobody has to maintain an HTML template.
type Message struct {
	Subject string
	Body    string
}

func footer(site string) string {
	return "\n\n— " + site
}

func VerifyEmail(site, link string) Message {
	return Message{
		Subject: "Confirm your email for " + site,
		Body: "Confirm this address to get notified when we go live:\n\n" + link +
			"\n\nThe link expires in 48 hours. If you didn't sign up, ignore this email." + footer(site),
	}
}

func ResetPassword(site, link string) Message {
	return Message{
		Subject: "Reset your " + site + " password",
		Body: "Someone asked to reset the password for this account. To choose a new one, open:\n\n" + link +
			"\n\nThe link expires in one hour. If it wasn't you, ignore this email; your password is unchanged." + footer(site),
	}
}

func WelcomeMember(site, tier, accountLink string) Message {
	return Message{
		Subject: "Welcome to " + site + " " + tier,
		Body: fmt.Sprintf("Thanks for becoming a %s member of %s. Members-only streams and replays are unlocked now.\n\n"+
			"Manage your membership any time from your account:\n%s", tier, site, accountLink) + footer(site),
	}
}

func WentLive(site, channel, title, link, unsubscribeLink string) Message {
	subject := channel + " is live"
	if title = strings.TrimSpace(title); title != "" {
		subject += ": " + title
	}
	return Message{
		Subject: subject,
		Body: fmt.Sprintf("%s just went live.\n\nWatch now: %s\n\nDon't want these? Turn off go-live emails: %s",
			channel, link, unsubscribeLink) + footer(site),
	}
}

func StaffAlert(site, text, link string) Message {
	return Message{
		Subject: "[" + site + "] " + text,
		Body:    text + "\n\n" + link + footer(site),
	}
}
