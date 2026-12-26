# 360dialog WhatsApp

Register `dialog360.New(nil)` and use `WhatsAppExecutor.SendWhatsApp`. The account is `phoneNumber`, the sending
number in international format with its plus, the number's `apiKey`, and `webhookSecret`, the 360dialog
account's platform secret. There are no sender settings. The key selects the number, so the connection
check reports a key of another number than `phoneNumber`, when 360dialog's answer names the number.

It sends marketing templates only, to `/marketing_messages`: a template of another category is refused. The template
body, webhook envelope and error codes are those of Meta's Cloud API.
[The `meta` provider](../meta/README.md#webhooks) describes what a webhook's items carry.

Webhooks are verified by `x-360dialog-signature`, the hex HMAC-SHA256 of the raw body keyed with the platform secret.
The signature carries no time. There is no verification challenge. The customer sets the webhook URL in the Hub: hook
setup is not offered, since 360dialog documents no call that releases a webhook. Some refusals carry no code, and an
unrecognized one stays unclassified. 360dialog documents marketing stop and resume events only for coexistence numbers.

Logo: [source](https://avatars.githubusercontent.com/u/257574669?s=128&v=4)
