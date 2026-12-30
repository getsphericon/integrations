# Tilda

`providers/tilda` is a Data source with no account and no API calls. Its reception settings hold
`webhookKey`, a key of the customer's own. It is entered with the address under Site Settings, Forms,
Webhook as an API key named `webhookKey`, sent by POST, and Webhook is ticked in each form block. Tilda
signs nothing. Leave its Send JSON option off: only a form-encoded body is read. Tilda gives no API to
read a submission back, so the key is all that authenticates one: a submission without it, or with
another, is unauthentic. The `test=test` request Tilda posts when the address is saved is answered with
200 and does nothing; only a wrong key refuses it. The caller answers within five seconds, after which
Tilda tries twice more.

A submission is an Identify by email and a `Form Submitted` Track with `formId` (the form's block) and
`responseId` (`tranid`, the lead's number), which also make the message ID. The traits are the fields
named `Email` (or `E-mail`), `Name` and `Phone`, in any case of the letters. A submission with no
address in such a field, or with several different ones, is ignored. The event has no time of its own, as
Tilda sends none.

The phone number is given in E.164 when it has a plus. Without one, eleven digits that begin with 7 or 8 are
read as a number of Russia or Kazakhstan, and digits that begin with the code of Armenia, Azerbaijan, Belarus,
Georgia, Kyrgyzstan, Moldova, Tajikistan, Turkmenistan, Ukraine or Uzbekistan as a number of that country. Any
other is passed as typed, as is one with an extension or other text beside it, or one that cannot exist.

## Left out

- **Every other field**, the cookies included: Tilda does not say whether a field takes a choice or text
  the person typed.
- **Orders and payments.** A cart's submission can be sent before it is paid, and Tilda documents nothing
  in it that tells a paid order from an unpaid one, so no order is reported. It is still a `Form
  Submitted` event when it has an email address.
- **Consent.** Tilda does not tell what the person was shown or ticked, so none is reported.
- **Past submissions.** The API of Tilda gives pages, not leads, so there is no import.

Logo: [source](https://static.tildacdn.net/tild3435-6532-4565-b865-666139353136/6210favicon_48_48_.ico)
