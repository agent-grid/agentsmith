# AgentSmith launch reflection

Product Hunt launch day, Dec 15, 2026, 08:00 UTC to Dec 16, 08:00 UTC. Written the night of the launch from the outreach database, the hourly snapshots and the send logs.

> **The founder's frame.** By upvotes, this was the weakest of the founder's Product Hunt launches. But there was no stress and no spam: the agents started conversations and the founder just talked to people. That gave **the best feedback of any launch**, from about 100 people who wrote back. The big lesson: **boost the social posts and their impressions instead of linking straight to Product Hunt, and take more shots.**

## 1. The numbers

| Metric | Value |
|---|---|
| Product Hunt points | **42** (24 comments) |
| People contacted | **870** (643 LinkedIn, 227 X) |
| People who replied | **94** (11% of everyone contacted) |
| GitHub release downloads | **196** (181 at the first reading); stars flat at 37 |

| Platform | Contacted | Replied | Reply rate | Notes |
|---|---|---|---|---|
| LinkedIn DMs | 643 | 72 | 11% | Discovery questions to technical people and founders got the deepest answers. Warm "been a while" openers got the most replies. |
| X (public replies + DMs) | 227 | 22+ | ~10% (partial) | Public replies to people posting about CI pain got short, technical answers. DMs went out late (from 03:50 UTC) and were mostly vote notes. The X DM count is partial because X Chat could not be read in full. |
| **Total** | **870** | **94** | **11%** | About 35 threads turned into a real back-and-forth (3 or more messages from them, or the founder replied in person). |

### Other launch-day channels

- **Calculator:** launched on the landing page (`agentgrid.sh/agentsmith/calculator`). It uses Erlang C to size a fleet for a target queue time and says when hosted is cheaper. It was linked in the Show HN draft and the scorecard; visits were not tracked.
- **Show HN:** not posted yet; scheduled for Dec 16, so there is no result to report. On the same theme, a "run GitHub Actions on your Mac/Linux" Show HN got 3 points (Nov 17), and a YC Launch HN for "self-improving CI for agent-volume repos" got 89 points and 54 comments.
- **Email (Resend):** the scorecard notes "+5 since the Resend email" around 01:00–01:40 UTC, together with the circle-back below.
- **Reddit:** scheduled separately, not part of this day's numbers.

### Product Hunt points through the day

Points were read about every 30 minutes from 16:56 UTC (the first reading). Before that the agents were busy with the first send wave and no reading was taken.

| Time (UTC) | Points | Note |
|---|---|---|
| Dec 15 16:56 | 14 | first reading |
| Dec 15 19:56 | 25 | after the "ranking push" |
| Dec 16 ~00:00 | 28 | |
| Dec 16 01:00–01:40 | 28 → 31 | circle-back to everyone who had replied |
| Dec 16 02:11 | 35 | |
| Dec 16 05:44 | 40 | |
| Dec 16 06:33 | 42 | flat from here to the end |

### Hourly scorecard (00:00 to 08:00 UTC, Dec 16)

| Hour (UTC) | LinkedIn DMs | X replies | New stars | Downloads (total) | PH upvotes |
|---|---|---|---|---|---|
| 00:00 | 16 | 0 | 0 | 194 | 28 |
| 01:00 | 6 | 0 | 0 | 194 | 31 |
| 02:00 | 22 | 11 | 0 | 194 | 36 |
| 03:00 | 0 | 16 | 0 | 194 | 37 |
| 04:00 | 0 | 8 | 0 | 194 | 38 |
| 05:00 | 0 | 13 | 0 | 196 | 40 |
| 06:00 | 0 | 20 | 0 | 196 | 42 |
| 07:00 | 0 | 14 | 0 | 196 | 42 |
| 08:00 | 0 | 0 | 0 | 196 | 42 |

Rows are hour buckets, not observation times: each shows the counts read during that hour. Downloads are all release assets, all versions.

### The launch posts (read about every 30 minutes from 23:21 UTC)

| Time (UTC) | LinkedIn reactions | LinkedIn comments | LinkedIn impressions | X likes | X replies | X reposts | X views |
|---|---|---|---|---|---|---|---|
| Dec 15 18:59 | 11 | 7 | 310 | – | – | – | – |
| Dec 15 23:21 | 18 | 9 | 473 | – | – | – | – |
| Dec 16 02:30 | 20 | 9 | 568 | 15 | 6 | 3 | 873 |
| Dec 16 04:10 | 20 | 9 | 579 | 16 | 6 | 3 | 1,118 |
| Dec 16 06:15 | 21 | 9 | 602 | 16 | 6 | 4 | 1,271 |
| **Dec 16 08:05 (final)** | **21** | **9** | **630** | **16** | **6** | **4** | **1,380** |

For scale: a couple of the founder's earlier CI posts reached about 150k–200k views across platforms. The launch posts reached about 2,000 combined.

### Compared with the founder's past Product Hunt launches

| Launch | Date | Points | Comments |
|---|---|---|---|
| AudiowaveAI | May 2024 | 212 | 45 |
| PictureThat | Oct 2017 | 153 | 17 |
| AgentGrid | Jul 2026 | 77 | 55 |
| **AgentSmith** | **Dec 2026** | **42** | **24** |

Read from the public Product Hunt pages. A quiet 2018 relaunch of PictureThat (3 points) is left out as not a main launch. The trend is down across the three AI-era launches, which fits the founder's own read that Product Hunt has become "very gamified" and sends less traffic than it used to.

## 2. Timeline: what we changed and what it did

| Time (UTC) | Change | Effect on votes | Effect on replies |
|---|---|---|---|
| Dec 15 08:00–14:25 | Launch-note wave from Coordinator scripts: about 50–65 messages an hour, the Product Hunt link plus "would love your take". | 14 points by 16:56 | Congratulations and "will check it out"; few details. |
| 14:25 | Outreach agent takes over sending queued drafts on LinkedIn and X (public replies to people posting about CI pain). | Slow climb | First technical replies on X (Forgejo, own CI, hardware). |
| 17:57–19:01 | "Ranking push": discovery DMs end with the PH link; goal is upvotes and rank until 08:00; warmest contacts first. | **14 → 22** (25 by 19:56) | Discovery questions start returning bills and setups. |
| 19:33–20:57 | People with a real past conversation go first, with a "been a while!" opener; widened to any role. | 25 → 26 | **Most replies of the day**; many personal catch-ups. |
| 22:01 | Stop non-technical launch notes: **0 votes from 55**. Only discovery DMs to technical people and founders, one every 3 minutes. | 26 | Fewer but better replies. |
| ~22:30–01:00 | DMs link the founder's LinkedIn post ("would love your take in the comments"), X replies link the X launch post. | 26 → 28 (flat) | LinkedIn post +2 reactions; impressions rose slowly. |
| 01:00–01:40 | **Circle-back**: everyone who had replied gets one note with the direct PH link and a "support" ask (31 on LinkedIn, 8 on X). Resend email in the same window. | **28 → 31 (01:42) → 35 (02:11)** | Several "upvoted"; a few new conversations. |
| 02:00–02:42 | Discovery DMs link PH again, plus "the story behind it is on my profile"; X ramp-up (question first, post link on about half). LinkedIn fresh contacts exhausted. | **35 → 37** | X: queue times, harness monitoring, compute sellers. |
| 03:50–06:15 | X DMs unlocked: nudges to the warmest tier, thank-you DMs to public repliers, then mutuals. | **37 → 41** | "I'll support", a live chat with a new user. |
| 06:20–07:46 | Final push, votes only: 46 X DMs to mutuals and launch-post likers. | 42 at 06:33, then flat to the end | Almost none. |

## 3. What worked

- **Asking people who had already engaged.** The circle-back to existing repliers with the direct link was the only move that clearly moved the count: +7 points in about an hour.
- **Discovery questions.** "What do you use, roughly what's the bill, have you tried self-hosting?" produced the richest feedback of any launch: bills, setups, objections and feature requests from about 45 people (see [feedback.md](feedback.md)).
- **Warm openers.** "Been a while!" to people with a real past conversation brought the most replies, one booked call and another offered.
- **Agents doing the first touch, the founder doing the talking.** No stress and no spam: about 870 first messages went out at a steady pace, and the founder spent their time in real conversations.
- **Public replies to people posting about CI pain on X.** They got short but technical answers and surfaced the sharpest questions (isolation, caches, capacity).

## 4. What didn't

- **The posts were never boosted.** About 630 LinkedIn impressions and 1,380 X views. For most of the day messages linked straight to Product Hunt; linking the posts was tried for only a few hours mid-day, and nothing boosted them, so they never built the momentum to carry themselves.
- **Non-technical launch notes:** 0 votes from 55.
- **Cold vote asks at the end:** 46 X DMs in the last 90 minutes moved nothing.
- **Linking to the LinkedIn post for comments mid-day** didn't move votes or the post much in the hours it ran.
- **Tooling friction:** X Chat and lazy lists don't render while the AgentGrid window is covered, so X DMs only started at 03:50 UTC, and 22 LinkedIn replies sat unread until the end of the day.
- **No GitHub star movement** (37 all day). Downloads moved a little (181 → 196), the nicest quantitative surprise.

## 5. Lessons

1. **Impressions first; everything follows the post.** Link to the post, not the PH page, and boost it all day. A post with momentum brings voters we don't have to message.
2. **Take more shots.** One launch post is one lottery ticket. The earlier CI posts that reached 150k–200k views were luck plus volume.
3. **Votes come from people who already know you and already engaged.** Strangers give feedback, friends give votes. Plan the two as different jobs.
4. **The conversations were the real win.** The launch was a forcing function to talk to about 100 people; keep that pipeline running after launch day.
5. **Segment the question:** big-company engineers don't care about the bill; ask about speed and queue times instead.
6. **LinkedIn rate limit.** LinkedIn temporarily restricted the account for accessing "an unusually high volume of LinkedIn profile data" after launch-day automation opened several hundred profiles in about a day. LinkedIn publishes no number; reports suggest roughly 80–150 profile views a day for a free account, flagged sooner when visits are fast and evenly spaced. **Rule going forward:** no more than 100 contacts a day, paced irregularly, and count profile loads rather than messages (each automated contact opens the profile and the compose window, and reply checks revisit them, so 100 contacts can mean 200+ loads; keep automated loads well under that). A second restriction lasts longer and can become permanent.

## 6. Next time

1. **Week before:** post 3–5 pieces on the story (the CI bill curve, the Mac mini, the calculator, "agents changed CI volume"), and boost the best one into launch day. Line up warm supporters to follow the PH page ahead of time.
2. **Launch day:** several posts, not one: a morning launch post, a midday demo video, an evening numbers or lessons update. Every DM links the post of the moment.
3. **First 4 hours:** circle-back-style direct notes to the warmest 50–100 people (who already know the product) right at the start, instead of at hour 17.
4. **Discovery as its own track:** run the discovery questions on a normal weekday too, without the vote pressure.
5. **Lead with Hacker News for developers:** some developers told us they discover products on HN, not Product Hunt. Pair Show HN with the calculator.
6. **Tooling:** run outreach in a visible window or on a dedicated machine so X Chat renders; save every reply to the conversation tables as it arrives so nothing sits unread. Stay under the LinkedIn limit in lesson 6.
7. **Measure:** UTM-tag every link (post, PH, calculator, repo) so we can tell which messages turned into visits, downloads and stars.

## 7. Ready-to-post drafts

### LinkedIn

```text
We launched AgentSmith on Product Hunt yesterday. By upvotes, it was my weakest launch: 42 points. My previous launches got 77, 153 and 212.

And I'd do it again tomorrow.

Instead of blasting a link, we started real conversations. About 870 messages went out, around 100 people wrote back, and dozens of those turned into proper conversations about how their teams run CI. It's the best feedback I've had from any launch.

What I learned:
• CI cost only really hurts one group: small teams paying around $200 a month on GitHub Actions or Blacksmith. Most of them didn't know they could run the same workflows on machines they already own.
• At bigger companies nobody cares about the bill. They care about speed, queue times and CI that's too complex.
• Coding agents are changing CI: teams merging 30 PRs a day, agents writing tests that bloat run times, "slop CI" that's always red.
• The hard questions are the right ones: job isolation, caches across machines, and what happens when your own machine is full. We're on it.

The lesson for next time: invest in the post, not the link. Our launch posts got about 2,000 views combined, while a couple of my earlier CI posts reached 150k+. Everything follows impressions. So: more posts, more shots.

No stress, no spam, lots of great conversations. Thank you to everyone who wrote back 🙏

AgentSmith is open source (MIT) and runs GitHub Actions on machines you own: github.com/agent-grid/agentsmith
```

### X

```text
Launched AgentSmith on Product Hunt yesterday.

42 upvotes, my weakest launch yet.

Also my best for feedback: ~870 messages, ~100 replies, dozens of real CI conversations.

Lesson: push the post, not the link. Impressions first, everything follows.

github.com/agent-grid/agentsmith
```

The X draft is about 260 characters. Both drafts name no one who replied and ask for nothing.
