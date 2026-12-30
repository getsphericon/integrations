package integrations

import v1 "github.com/getsphericon/integrations/gen/integration/v1"

// The categories of the bundled adapters. An adapter that fits one uses it, so that two adapters do not
// give one id two titles.

// CategoryMessaging is a service that sends messages to people.
func CategoryMessaging() *v1.Category { return category("messaging", "Messaging") }

// CategorySMS is a service that sends text messages.
func CategorySMS() *v1.Category { return category("sms", "SMS") }

// CategoryEmail is a service that sends email.
func CategoryEmail() *v1.Category { return category("email", "Email") }

// CategoryChat is a messaging app.
func CategoryChat() *v1.Category { return category("chat", "Chat") }

// CategoryPush is a service that sends notifications to apps.
func CategoryPush() *v1.Category { return category("push", "Push") }

// CategoryCommerce is an online store.
func CategoryCommerce() *v1.Category { return category("commerce", "Commerce") }

// CategoryCRM is a record of customers and deals.
func CategoryCRM() *v1.Category { return category("crm", "CRM") }

// CategoryAdvertising is an advertising platform.
func CategoryAdvertising() *v1.Category { return category("advertising", "Advertising") }

// CategoryPayments is a service that takes payments.
func CategoryPayments() *v1.Category { return category("payments", "Payments") }

// CategorySupport is a support desk.
func CategorySupport() *v1.Category { return category("support", "Support") }

// CategoryForms is a form or survey builder.
func CategoryForms() *v1.Category { return category("forms", "Forms") }

// CategoryScheduling is a service that books meetings.
func CategoryScheduling() *v1.Category { return category("scheduling", "Scheduling") }

// CategoryDatabase is a database read for its data.
func CategoryDatabase() *v1.Category { return category("database", "Database") }

// CategoryCDP is a customer data platform, which forwards the events it collects.
func CategoryCDP() *v1.Category { return category("cdp", "CDP") }

// CategoryAutomation is a service that runs workflows between other services.
func CategoryAutomation() *v1.Category { return category("automation", "Automation") }

func category(id, title string) *v1.Category { return &v1.Category{Id: id, Title: title} }
