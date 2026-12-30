# AWS End User Messaging SMS

The account is an AWS region, an IAM user's access key (`accessKeyId`, `secretAccessKey`) and the ARN of one Amazon SNS
topic (`topic`). The sender is an `originationIdentity` (phone number, sender ID, pool ID or ARN), a `messageType`
(`PROMOTIONAL` by default, or `TRANSACTIONAL`) and a `configurationSet`. AWS sends without one but publishes no delivery
event, so the adapter requires it.

The key needs these IAM actions:

- `sms-voice:SendTextMessage` to send;
- `sms-voice:DescribeAccountAttributes` to tell whether the account is in the SMS sandbox (optional: without it the
  connection check leaves this unsaid).

`sts:GetCallerIdentity`, which gives the account ID, needs no permission.

AWS takes no callback URL per message, so `delivery_callback_url` is not used. The customer points two sources at the
topic: the configuration set's SNS event destination (delivery events) and the number's two-way SMS setting (replies),
and subscribes the callback URL to the topic over HTTPS with raw message delivery off. The adapter returns the
`confirmation_url` of the subscription. Callbacks are verified by the SNS signature, the topic ARN and a signed
timestamp no older than 24 hours. The SNS `MessageId` is the event ID.

Only a final `TEXT_` event makes a delivery notice; `UNKNOWN` makes none. By default AWS
answers `STOP` and `HELP` itself, puts the person on its opt-out list and does not publish the reply, so the opt-out
is first seen when a later send is refused as opted out. With
[self-managed opt-outs](https://docs.aws.amazon.com/sms-voice/latest/userguide/opt-out-list-self-managed.html) on the
number or pool those replies are published (`opted_out` stays false), and answering and honoring them is the caller's
part. Carriers handle the opt-outs of US toll-free numbers.
There is no account balance and no send quota figure.

Logo: [source](https://avatars.githubusercontent.com/u/2232217?s=128&v=4), the AWS mark
