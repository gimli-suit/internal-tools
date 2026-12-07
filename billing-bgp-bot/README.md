# Billing BGP Bot 🤖

This repository holds the logic for the billing team's best goto-person bot. It's responsibilities are:

- One: Act as a first responder for inbound requests in our public slack channel [#billing](https://tailscale.slack.com/archives/C04KZREG0DA)
- Two: Review our service logs/[operational dashboards](https://mon.corp.ts.net/d/Y1-z8H8Vk/billing?orgId=1&amp;from=now-2d&amp;to=now&amp;timezone=utc) and report anomalies to the team in [#billing-alerts](https://tailscale.slack.com/archives/C0APRM6PLU9)
- Three: During incidents, support the billing team's BGP (on-call person) with stopping the bleeding and root cause analysis

## One: First Responder

### When a request comes into our public channel, the bot should

- Review the request and run it against our [knowledge base](https://app.notion.com/p/tailscale/BGP-Runbook-40d69ad066a7801ea7f0ec16773411dd?source=copy_link).
- If it finds a match, apply the runbook attached to the [knowledge base](https://app.notion.com/p/tailscale/BGP-Runbook-40d69ad066a7801ea7f0ec16773411dd?source=copy_link) item
- Notify the billing BGP ([@billing-bgp](https://tailscale.slack.com/admin/user_groups)) of the action taken so that they are aware
- If it doesn't find anything in the [knowledge base](https://app.notion.com/p/tailscale/BGP-Runbook-40d69ad066a7801ea7f0ec16773411dd?source=copy_link), ping the ([@billing-bgp](https://tailscale.slack.com/admin/user_groups)) so that they can manually intervene. We will then learn from their action and update the [knowledge base](https://app.notion.com/p/tailscale/BGP-Runbook-40d69ad066a7801ea7f0ec16773411dd?source=copy_link) for future reference
- At the end of the day, post a summary/report of the inbound requests, actions taken, requests satisfied and requests pending in the [#billing](https://tailscale.slack.com/archives/C04KZREG0DA) channel and ping the ([@billing-bgp](https://tailscale.slack.com/admin/user_groups)) to review.

## Two: Review service health

### On a regular cadence of one per 30min, the bot should

- Callout any suspicious logs([Abacus](https://kibana.corp.ts.net/app/discover#/?_g=\(filters:!\(\),refreshInterval:\(pause:!t,value:1200\),time:\(from:now-15m,to:now\)\)&amp;_a=\(columns:!\(message\),dataSource:\(dataViewId:'0a0fbbcf-d027-4a88-b6b7-156b961743c9',type:dataView\),filters:!\(\),grid:\(columns:\(host.hostname:\(width:121\)\)\),interval:auto,query:\(language:kuery,query:''\),sort:!\(!\(timestamp,desc\)\)\)), [legacy-billing](https://kibana.corp.ts.net/app/discover#/?_g=\(filters:!\(\),refreshInterval:\(pause:!t,value:1200\),time:\(from:now-15m,to:now\)\)&amp;_a=\(columns:!\(message\),dataSource:\(dataViewId:'86837a6b-830a-49e4-b5c6-7c239e9b575a',type:dataView\),filters:!\(\),grid:\(columns:\(host.hostname:\(width:121\)\)\),interval:auto,query:\(language:kuery,query:''\),sort:!\(!\(timestamp,desc\)\)\))) (errors, warnings) to the [@billing-bgp](https://tailscale.slack.com/admin/user_groups) in the [#billing-alerts](https://tailscale.slack.com/archives/C0APRM6PLU9) channel
- Callout any anomalies observed in our [operational dashboard](https://mon.corp.ts.net/d/Y1-z8H8Vk/billing?orgId=1&amp;from=now-2d&amp;to=now&amp;timezone=utc) to the [@billing-bgp](https://tailscale.slack.com/admin/user_groups) in the [#billing-alerts](https://tailscale.slack.com/archives/C0APRM6PLU9) channel
- When an alert is posted in the [#billing-alerts](https://tailscale.slack.com/archives/C0APRM6PLU9) channel, it should:
  - Try to understand the root cause
  - Post a summary of the root cause to the [@billing-bgp](https://tailscale.slack.com/admin/user_groups) so that they can quickly take action if needed

## Three: Incident Support

### During an incident, the bot should

- Identify that the team is having an incident via the Pager Duty page for the team's rotation
- Ping the [@billing-bgp](https://tailscale.slack.com/admin/user_groups) in the [#billing-alerts](https://tailscale.slack.com/archives/C0APRM6PLU9) channel and ask them for an update of the incident
- Look through logs([Abacus](https://kibana.corp.ts.net/app/discover#/?_g=\(filters:!\(\),refreshInterval:\(pause:!t,value:1200\),time:\(from:now-15m,to:now\)\)&amp;_a=\(columns:!\(message\),dataSource:\(dataViewId:'0a0fbbcf-d027-4a88-b6b7-156b961743c9',type:dataView\),filters:!\(\),grid:\(columns:\(host.hostname:\(width:121\)\)\),interval:auto,query:\(language:kuery,query:''\),sort:!\(!\(timestamp,desc\)\)\)), [legacy-billing](https://kibana.corp.ts.net/app/discover#/?_g=\(filters:!\(\),refreshInterval:\(pause:!t,value:1200\),time:\(from:now-15m,to:now\)\)&amp;_a=\(columns:!\(message\),dataSource:\(dataViewId:'86837a6b-830a-49e4-b5c6-7c239e9b575a',type:dataView\),filters:!\(\),grid:\(columns:\(host.hostname:\(width:121\)\)\),interval:auto,query:\(language:kuery,query:''\),sort:!\(!\(timestamp,desc\)\)\))) and codebase to try to identify:
  - Quick step to mitigate customer impact (first and most important job)
  - Dig deeper to find the root cause 
- Callout any suspicious logs (errors, warnings) to the [@billing-bgp](https://tailscale.slack.com/admin/user_groups) in the [#billing-alerts](https://tailscale.slack.com/archives/C0APRM6PLU9) channel
- Callout any anomalies observed in our [operational dashboard](https://mon.corp.ts.net/d/Y1-z8H8Vk/billing?orgId=1&amp;from=now-2d&amp;to=now&amp;timezone=utc) to the [@billing-bgp](https://tailscale.slack.com/admin/user_groups) in the [#billing-alerts](https://tailscale.slack.com/archives/C0APRM6PLU9) channel
- When an alert is posted in the [#billing-alerts](https://tailscale.slack.com/archives/C0APRM6PLU9) channel, it should:
  - Try to understand the root cause
  - Post a summary of the root cause to the [@billing-bgp](https://tailscale.slack.com/admin/user_groups) so that they can quickly take action if needed
