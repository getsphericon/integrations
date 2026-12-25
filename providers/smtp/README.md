# SMTP

Register `smtp.New(smtp.Connection{}, false)` to send app-built MIME with
`EmailExecutor.SendEmail` in either execution mode. Supply the SMTP credentials
(`host`, `port`, and optionally `username` and `password`), the SMTP envelope,
and MIME bytes with CRLF line endings. The adapter preserves the MIME contents
and leaves DKIM, tracking, and Message-ID generation to the caller. A message can
contain up to 3 MiB of MIME, and the whole request must fit within 4 MiB. SMTP
relays may enforce a lower limit.

Mailgun and Postmark take no `host`. Mailgun takes a `region` (`us` or `eu`) and Postmark a
`messageType` (`broadcast` or `transactional`). `smtp.Host` returns the relay they select.

SMTP acceptance establishes no delivery, bounce, or complaint reporting.
SMTP on port 465 uses implicit TLS. Other public relays require STARTTLS.
The standalone server allows only public addresses and standard SMTP ports
(25, 465, 587, 2525). Only an embedded caller under operator control should allow
a private relay.

## SendGrid, Resend and Brevo

`smtp.NewSendGrid`, `smtp.NewResend` and `smtp.NewBrevo` send through each service's relay.
SendGrid takes a `region` (`global` or `eu`). SendGrid's and Resend's SMTP username is fixed, so
the account holds only an API key, with an `accountId` for SendGrid and a `domain` for Resend to
tell accounts apart.

Each reads its own delivery callbacks, and the plain SMTP adapter reads them too. SendGrid's are
verified with the webhook's ECDSA public key, Resend's with its Svix signing secret, and Brevo,
which signs nothing, with the HTTP Basic credential set on the webhook. A SendGrid callback, and
a batched one of Brevo, can carry more than one notice.

Resend replaces the Message-ID of a message. `SendEmail` therefore returns Resend's email id as
`message_id` when the relay's reply names it, and Resend's events are matched by that id. The
plain SMTP adapter does the same for `smtp.resend.com`. Opens and clicks are not reported: turn SendGrid's tracking off, and
ask Brevo to turn off its own.

## Mailjet, SMTP2GO and SocketLabs

`smtp.NewMailjet`, `smtp.NewSMTP2GO` and `smtp.NewSocketLabs` send through each service's relay. Mailjet's
login is the API key and its secret key; SMTP2GO's is an SMTP user; SocketLabs' is the SMTP credential of a
server or subaccount, with a `gateway` setting (`smtp` or `smtp-cx`) for the address shown beside it.
The plain SMTP adapter reads their callbacks too.

Mailjet and SMTP2GO sign nothing: their webhooks are held to a username and password (Basic authentication).
SocketLabs puts the webhook's Secret Key in every body, which is compared with `secretKey`. Opens, clicks
and unsubscribes are not reported, and Mailjet and SMTP2GO report no delays. A
permanent Mailjet bounce is hard only when its error is about the address or its domain. SMTP2GO's webhook must be set
to JSON and list `X-Sphericon-Origin` under its email headers. SocketLabs' complaint events may carry no
Message-ID.

## Deployment option

`smtp.allowPrivateHosts`: `false`. Customer relays must use public hosts and ports 25, 465, 587 or 2525. Set `true` only where
callers may reach private hosts and arbitrary ports. Also applies to Mailgun and Postmark. Brevo, Mailjet,
Resend, SendGrid, SMTP2GO and SocketLabs have fixed relays.

## Logos

- [mailgun](https://www.mailgun.com/wp-content/themes/simpletexting-theme-blank/assets/favicon/android-chrome-192x192.png?format=png)
- [postmark](https://postmarkapp.com/images/apple-touch-icon.png)
- [sendgrid](https://www.twilio.com/content/dam/twilio-com/core-assets/social/apple-touch-icon.png), Twilio's mark, which SendGrid's site uses
- [resend](https://resend.com/static/favicons/favicon-marketing@152x152.png)
- [brevo](https://www.brevo.com/favicon.ico), its largest image saved as PNG
- [mailjet](https://avatars.githubusercontent.com/u/1148168?s=128&v=4)
- [smtp2go](https://avatars.githubusercontent.com/u/25889135?s=128&v=4)
- [socketlabs](https://avatars.githubusercontent.com/u/279523?s=128&v=4)
