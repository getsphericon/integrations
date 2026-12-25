# Twilio SMS

Supply the Account SID and Auth Token for callback verification. An optional API key pair
can authorize API calls. List numbers or Messaging Services before choosing a sender.
For reply-capable senders, claim the resource before changing the webhook. The manifest
advertises `CAPABILITY_HOOK_SETUP`: `ConfigureHook` points a number's incoming
webhook, or a Messaging Service's incoming webhook and status callback, at the caller's URL, and
`InspectHook` reads the number's `SmsUrl` or the service's `InboundRequestUrl`, held when an
application, a Messaging Service, a fallback URL or a method other than POST answers a number, or
when a service's numbers take inbound. An alphanumeric sender has no callback and answers
`UNSUPPORTED` to both. Forward the
public URL, form bytes and Twilio signature unchanged. The caller applies consent changes
only after verification. See [Twilio setup](https://getsphericon.com/docs/integrations/twilio).

## Deployment option

`twilio.endpoint`: an HTTP(S) base URL in place of Twilio's public REST and Messaging Services APIs. One can serve both.

Logo: [source](https://www.twilio.com/content/dam/twilio-com/core-assets/social/apple-touch-icon.png)
