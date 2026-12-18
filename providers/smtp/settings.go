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
}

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
	case MailgunID:
		return ValidPort(port, false)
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
		return `{"type":"object","required":["region","port","username","password"],"x-identity":["region","username"],"properties":{` +
			`"region":{"type":"string","title":"Region","description":"The Mailgun region your sending domain belongs to. Logins of one region do not work in the other.","enum":["us","eu"],"x-labels":{"us":"US","eu":"EU"}},` +
			`"port":` + listedPorts + `,` +
			`"username":{"type":"string","title":"Username","description":"The full SMTP login, such as postmaster@mg.example.com. Find it in Mailgun under Domain settings, SMTP credentials."},` +
			`"password":{"type":"string","title":"Password","description":"The SMTP password of that login, not your Mailgun password or an API key. If you do not have it, reset it under SMTP credentials.","writeOnly":true}}}`
	case PostmarkID:
		return `{"type":"object","required":["messageType","port","username","password"],"x-identity":["messageType","username"],"properties":{` +
			`"messageType":{"type":"string","title":"Message type","description":"The type of the Postmark message stream you send through. Newsletters and campaigns need a broadcast stream.","enum":["broadcast","transactional"],"x-labels":{"broadcast":"Broadcast","transactional":"Transactional"}},` +
			`"port":{"type":"string","title":"SMTP port","description":"Keep 587. If your network blocks it, try 2525.","default":"587","enum":["587","2525","25"],"x-labels":{"587":"587 (STARTTLS)","2525":"2525 (STARTTLS)","25":"25 (STARTTLS, often blocked)"}},` +
			`"username":{"type":"string","title":"Username","description":"The Access Key of the stream's SMTP token. Generate the token in Postmark in the settings of the message stream."},` +
			`"password":{"type":"string","title":"Password","description":"The Secret Key of the same SMTP token. Postmark shows it only once.","writeOnly":true}}}`
	}
	port := listedPorts
	if a.anyPort() {
		port = `{"type":"string","title":"SMTP port","description":"Usually 587. Port 465 uses TLS from the start.","default":"587","pattern":"^[1-9][0-9]{0,4}$","examples":["587","465","2525","25"],"x-labels":{"587":"STARTTLS","465":"TLS from the start","2525":"STARTTLS","25":"STARTTLS, often blocked"}}`
	}
	return `{"type":"object","required":["host","port"],"x-identity":["host","port","username"],"properties":{` +
		`"host":{"type":"string","title":"SMTP host","description":"The server name only, such as smtp.example.com. Look for SMTP settings in your email provider's dashboard or help."},` +
		`"port":` + port + `,` +
		`"username":{"type":"string","title":"Username","description":"The SMTP login, often a full email address. Leave blank if the server needs no login."},` +
		`"password":{"type":"string","title":"Password","description":"Many providers issue a separate SMTP or app password and refuse the one you sign in with.","writeOnly":true}}}`
}

const listedPorts = `{"type":"string","title":"SMTP port","description":"Keep 587 unless your provider names another port. If your network blocks it, try 2525 or 465.","default":"587","enum":["587","465","2525","25"],"x-labels":{"587":"587 (STARTTLS)","465":"465 (TLS from the start)","2525":"2525 (STARTTLS)","25":"25 (STARTTLS, often blocked)"}}`
