# Acuity Scheduling

Acuity Scheduling is a Data source with a numeric User ID and an API key. Acuity offers its API on some of its plans only.

- The `appointments` subscription creates three webhooks (`appointment.scheduled`, `appointment.rescheduled`,
  `appointment.canceled`). Acuity signs them in `X-Acuity-Signature`, the base64 HMAC-SHA256 of the body with the
  account's API key, so the subscription's answer returns that key as `signingKey`. Turn the subscription on again after
  the key is reset. An account holds at most 25 webhooks.
- A webhook names the appointment only, so the callback returns a Notification reference and `ResolveNotification`
  reads the appointment. The events are Meeting Booked, Meeting Rescheduled, Meeting Canceled and, for a cancellation
  Acuity marks as a no-show, Meeting No-Show, with `eventTypeId`, `eventTypeName`, `startTime` and `endTime`.
- Acuity keeps no time of a rescheduling or a cancellation: those events are dated by the webhook's arrival, and a
  no-show by the appointment's start. A rescheduling is told apart from the next one by the time it moved to.
- The `appointments` stream imports Meeting Booked and Meeting No-Show, with the message ids of the live events. It
  cannot import reschedulings or cancellations, which have no time.
- People are named by email; an appointment without one is left out. Clients are not imported: Acuity's client list has
  no id and no pages. A booking records no marketing consent. Intake forms and notes are not read.

Logo: [source](https://github.com/AcuityScheduling.png)
