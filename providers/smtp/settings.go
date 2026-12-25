package smtp

// hosts maps the answer a person can give about their account to the relay that serves it, so
// nobody has to look up a server name.
var hosts = map[string]struct {
	setting string
	relays  map[string]string
}{
	MailgunID: {"region", map[string]string{
		"us": "smtp.mailgun.org", "eu": "smtp.eu.mailgun.org",
	}},
	PostmarkID: {"messageType", map[string]string{
		"transactional": "smtp.postmarkapp.com", "broadcast": "smtp-broadcasts.postmarkapp.com",
	}},
	SendGridID: {"region", map[string]string{
		"global": "smtp.sendgrid.net", "eu": "smtp.eu.sendgrid.net",
	}},
	SocketLabsID: {"gateway", map[string]string{
		"smtp": "smtp.socketlabs.com", "smtp-cx": "smtp-cx.socketlabs.com",
	}},
	UnisenderGoID: {"server", map[string]string{
		"go1": "smtp.go1.unisender.ru", "go2": "smtp.go2.unisender.ru",
	}},
	// A Provider with one server has no setting to choose it by.
	ResendID:  {"", map[string]string{"": "smtp.resend.com"}},
	BrevoID:   {"", map[string]string{"": "smtp-relay.brevo.com"}},
	MailjetID: {"", map[string]string{"": "in-v3.mailjet.com"}},
	SMTP2GOID: {"", map[string]string{"": "mail.smtp2go.com"}},
}

// fixedUsernames are the logins a Provider gives every account, so nobody is asked for them.
var fixedUsernames = map[string]string{SendGridID: "apikey", ResendID: "resend"}

// Host returns the relay a Connection's settings name, or an empty string when they name none.
func Host(providerID string, credentials map[string]string) string {
	if provider, ok := hosts[providerID]; ok {
		return provider.relays[credentials[provider.setting]]
	}
	return credentials["host"]
}

// validPort narrows ValidPort to the ports a named relay listens on.
func (a *Adapter) validPort(port int) bool {
	switch a.providerID {
	case MailgunID, SendGridID, MailjetID, SMTP2GOID, SocketLabsID:
		return ValidPort(port, false)
	case ResendID, UnisenderGoID:
		return ValidPort(port, false) && port != 2525
	case BrevoID:
		return ValidPort(port, false) && port != 25
	case PostmarkID:
		return ValidPort(port, false) && port != implicitTLSPort
	default:
		return ValidPort(port, a.anyPort())
	}
}

func (a *Adapter) anyPort() bool { return a.allowPrivate || a.connection.Public != nil }

func (a *Adapter) accountSchema() string {
	switch a.providerID {
	case MailgunID:
		return `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","required":["region","port","username","password"],"x-identity":["region","username"],"properties":{` +
			`"region":{"type":"string","title":"Region","description":"The Mailgun region your sending domain belongs to. Logins of one region do not work in the other.","oneOf":[{"const":"us","title":"US"},{"const":"eu","title":"EU"}]},` +
			`"port":` + listedPorts + `,` +
			`"username":{"type":"string","title":"Username","description":"The full SMTP login, such as postmaster@mg.example.com. Find it in Mailgun under Domain settings, SMTP credentials."},` +
			`"password":{"type":"string","title":"Password","description":"The SMTP password of that login, not your Mailgun password or an API key. If you do not have it, reset it under SMTP credentials.","writeOnly":true}}}`
	case PostmarkID:
		return `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","required":["messageType","port","username","password"],"x-identity":["messageType","username"],"properties":{` +
			`"messageType":{"type":"string","title":"Message type","description":"The type of the Postmark message stream you send through. Newsletters and campaigns need a broadcast stream.","oneOf":[{"const":"broadcast","title":"Broadcast"},{"const":"transactional","title":"Transactional"}]},` +
			`"port":{"type":"string","title":"SMTP port","description":"Keep 587. If your network blocks it, try 2525.","default":"587","oneOf":[{"const":"587","title":"587 (STARTTLS)"},{"const":"2525","title":"2525 (STARTTLS)"},{"const":"25","title":"25 (STARTTLS, often blocked)"}]},` +
			`"username":{"type":"string","title":"Username","description":"The Access Key of the stream's SMTP token. Generate the token in Postmark in the settings of the message stream."},` +
			`"password":{"type":"string","title":"Password","description":"The Secret Key of the same SMTP token. Postmark shows it only once.","writeOnly":true}}}`
	case SendGridID:
		return `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","required":["region","accountId","port","password"],"x-identity":["region","accountId"],"properties":{` +
			`"region":{"type":"string","title":"Region","description":"Choose EU only if your SendGrid subuser sends with EU data residency.","default":"global","oneOf":[{"const":"global","title":"Global"},{"const":"eu","title":"EU"}]},` +
			`"accountId":{"type":"string","title":"Account ID","description":"Tells this account apart from others. Find it in SendGrid under Settings, Account Details."},` +
			`"port":` + listedPorts + `,` +
			`"password":{"type":"string","title":"API key","description":"An API key with the Mail Send permission, from Settings, API Keys. SendGrid shows it only once.","writeOnly":true}}}`
	case ResendID:
		return `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","required":["domain","port","password"],"x-identity":["domain"],"properties":{` +
			`"domain":{"type":"string","title":"Sending domain","description":"A domain verified in this Resend account, such as mail.example.com. It tells this account apart from others."},` +
			`"port":{"type":"string","title":"SMTP port","description":"Keep 587. If your network blocks it, try 465.","default":"587","oneOf":[{"const":"587","title":"587 (STARTTLS)"},{"const":"465","title":"465 (TLS from the start)"},{"const":"25","title":"25 (STARTTLS, often blocked)"}]},` +
			`"password":{"type":"string","title":"API key","description":"A Resend API key that may send, from API Keys. Resend shows it only once.","writeOnly":true}}}`
	case BrevoID:
		return `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","required":["port","username","password"],"x-identity":["username"],"properties":{` +
			`"port":{"type":"string","title":"SMTP port","description":"Keep 587. If your network blocks it, try 2525 or 465.","default":"587","oneOf":[{"const":"587","title":"587 (STARTTLS)"},{"const":"465","title":"465 (TLS from the start)"},{"const":"2525","title":"2525 (STARTTLS)"}]},` +
			`"username":{"type":"string","title":"SMTP login","description":"The Login shown in Brevo under SMTP & API, SMTP, often ending in @smtp-brevo.com."},` +
			`"password":{"type":"string","title":"SMTP key","description":"An SMTP key from the same page, not an API key. Brevo shows it only once.","writeOnly":true}}}`
	case MailjetID:
		return `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","required":["port","username","password"],"x-identity":["username"],"properties":{` +
			`"port":` + listedPorts + `,` +
			`"username":{"type":"string","title":"API key","description":"The API key of your Mailjet account, shown as the username on its SMTP settings page."},` +
			`"password":{"type":"string","title":"Secret key","description":"The secret key that belongs to the API key, shown as the password on the same page.","writeOnly":true}}}`
	case SocketLabsID:
		return `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","required":["gateway","port","username","password"],"x-identity":["gateway","username"],"properties":{` +
			`"gateway":{"type":"string","title":"SMTP server","description":"The server address SocketLabs shows with your SMTP credentials, under Configuration, Key Manager.","default":"smtp","oneOf":[{"const":"smtp","title":"smtp.socketlabs.com"},{"const":"smtp-cx","title":"smtp-cx.socketlabs.com"}]},` +
			`"port":` + listedPorts + `,` +
			`"username":{"type":"string","title":"SMTP username","description":"The username shown under Configuration, Key Manager, SMTP Credentials of the server or subaccount."},` +
			`"password":{"type":"string","title":"SMTP password","description":"The SMTP password shown with that username, not your portal password or an API key.","writeOnly":true}}}`
	case UnisenderGoID:
		return `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","required":["server","port","username","password"],"x-identity":["server","username"],"properties":{` +
			`"server":{"type":"string","title":"Account server","description":"The Unisender Go server you registered on, as in the address of its dashboard.","oneOf":[{"const":"go1","title":"go1.unisender.ru"},{"const":"go2","title":"go2.unisender.ru"}]},` +
			`"port":{"type":"string","title":"SMTP port","description":"Keep 587. If your network blocks it, try 465.","default":"587","oneOf":[{"const":"587","title":"587 (STARTTLS)"},{"const":"465","title":"465 (TLS from the start)"},{"const":"25","title":"25 (STARTTLS, often blocked)"}]},` +
			`"username":{"type":"string","title":"User or project ID","description":"Your user ID, shown under your email address in Unisender Go, or the ID of one project."},` +
			`"password":{"type":"string","title":"API key","description":"The API key of that user or project.","writeOnly":true}}}`
	case SMTP2GOID:
		return `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","required":["port","username","password"],"x-identity":["username"],"properties":{` +
			`"port":` + listedPorts + `,` +
			`"username":{"type":"string","title":"SMTP username","description":"The username of an SMTP user, from SMTP2GO under Sending, SMTP Users."},` +
			`"password":{"type":"string","title":"SMTP password","description":"The password of that SMTP user, not your SMTP2GO login password or an API key.","writeOnly":true}}}`
	}
	port := listedPorts
	if a.anyPort() {
		port = `{"type":"string","title":"SMTP port","description":"Usually 587. Port 465 uses TLS from the start.","default":"587","pattern":"^[1-9][0-9]{0,4}$","examples":["587","465","2525","25"],"x-labels":{"587":"STARTTLS","465":"TLS from the start","2525":"STARTTLS","25":"STARTTLS, often blocked"}}`
	}
	return `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","required":["host","port"],"x-identity":["host","port","username"],"properties":{` +
		`"host":{"type":"string","title":"SMTP host","description":"The server name only, such as smtp.example.com. Look for SMTP settings in your email provider's dashboard or help."},` +
		`"port":` + port + `,` +
		`"username":{"type":"string","title":"Username","description":"The SMTP login, often a full email address. Leave blank if the server needs no login."},` +
		`"password":{"type":"string","title":"Password","description":"Many providers issue a separate SMTP or app password and refuse the one you sign in with.","writeOnly":true}}}`
}

const listedPorts = `{"type":"string","title":"SMTP port","description":"Keep 587 unless your provider names another port. If your network blocks it, try 2525 or 465.","default":"587","oneOf":[{"const":"587","title":"587 (STARTTLS)"},{"const":"465","title":"465 (TLS from the start)"},{"const":"2525","title":"2525 (STARTTLS)"},{"const":"25","title":"25 (STARTTLS, often blocked)"}]}`
