# Amazon SES

The Connection supplies a region, access key ID and secret access key. An optional HTTPS endpoint
supports compatible services. Private addresses and redirects are blocked. Sending settings
include the optional configuration set. SES receives raw MIME, including its existing headers
and signatures. An uncertain result must never be replayed.

Read-only inspection checks account quota and enforcement, configuration-set existence and
domain identity settings. A compatible service without the account call is checked without a
send quota, and no MAIL FROM records are recommended for any compatible endpoint. The executor
forwards no upstream error payload. The `SES.SendEmail` span of a failed send has an error status
and the code SES returned in `error.type`, or `other` for a code the adapter does not know and for
an error without a code; the message of the error is left out. Configure SNS signature verification for a specific topic,
or configure EventBridge event publishing with HTTP Basic authentication. Route the callback
through the application so it can persist verified delivery, bounce and complaint notices. A
verified SNS subscription confirmation asks the caller to confirm the subscription.

Logo: [source](https://raw.githubusercontent.com/awslabs/aws-icons-for-plantuml/main/dist/BusinessApplications/SimpleEmailService.png)

### Gmail Feedback-ID

The email use schema declares `x-feedback-id: inputs`. SendEmail takes the optional
per-message settings `feedbackIdA` (origin) and `feedbackIdB` (Workspace). The adapter
passes them as SES's feedback tags alongside any Test send tag. SES writes the header.
The caller leaves it out of MIME. A live check of the delivered header and its DKIM
coverage is still pending.
