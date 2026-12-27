# WhatsApp delivery (Kapso)

Kapso answers 200 when it takes a message, before WhatsApp has accepted it. A
message can still be refused afterwards, and that is reported only by webhook.

## Set up

1. Run the migrations (`20261226100000_whatsapp_messages.sql`) before the new code.
2. In Kapso, add a webhook (payload v2, buffering off) to
   `https://<backend host>/webhooks/kapso` for `whatsapp.message.delivered`,
   `whatsapp.message.read` and `whatsapp.message.failed`. Put its secret in
   `KAPSO_WEBHOOK_SECRET`. Until that is set, the endpoint answers 503.
3. Create these templates (language `en_US`, named variables) and get them approved:

| Template | Variables | Suggested text |
|---|---|---|
| `pass_confirmation` | name, event_name, sessions, valid_until | Hi {{name}}, your Monthly Pass for {{event_name}} is active. You have {{sessions}} to use until {{valid_until}}. Choose "Use my pass" at checkout. |
| `pass_expiring` | name, event_name, sessions, valid_until, link | Hi {{name}}, your Monthly Pass for {{event_name}} ends on {{valid_until}}. You still have {{sessions}} on it. Book here: {{link}} to use them in time. |
| `event_announcement` | name, event_name, message | Hi {{name}}, an update about {{event_name}}: {{message}} Thank you for booking with Myslotmate. |
| `host_application_alert` | name, city, phone | Already used; check that it exists and is approved. |

   Until a template is approved the server falls back to plain text, which
   arrives only if the person messaged us in the last 24 hours.
4. Open `event_reminder` in Kapso. If its variables are `{{1}} {{2}} {{3}}`, leave
   `KAPSO_REMINDER_TEMPLATE_PARAMS` empty. If they have names, list them in the
   order guest, event, time, for example `name,event_name,event_time`.

## Tickets and reminders

- A ticket is sent by the guest's own page. If none went out within about 5
  minutes, the server sends a plain one (upcoming guest bookings from the last 3 days).
- A refused ticket or reminder is tried again, up to 3 failures.
- When Kapso doesn't answer in time, the message may already be on its way, so it
  is not sent again.

## What failed?

```sql
SELECT created_at, kind, booking_id, error_code, error_title
FROM whatsapp_messages WHERE status = 'failed' ORDER BY created_at DESC LIMIT 50;
```

131047 = outside the 24-hour window (a template is missing). 131026 = the number
can't receive it, often because it isn't on WhatsApp.
