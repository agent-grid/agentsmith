# Reading an offline Cloud history report

Use the [export and history instructions](cloud-exit.md#1-save-history-while-you-still-have-access) to create a private HTML snapshot. Open it locally. The page needs no login, scripts or external assets. Keep both the report and the original export private.

Check the workspace and UTC export time first. **Online at export** describes the device at that time. A dash means the export has no value for that field. A measured zero appears as zero. Open **Metric samples** to see a device’s recorded readings.

## GitHub history

| What the report shows | How to interpret it |
| --- | --- |
| Selected repositories and jobs | These are the records included in the export. Expand **Selected repositories** to check the names and IDs. |
| GitHub data was stale at export | The saved rows are readable but may be incomplete. Check the last sync time and any error code before relying on the totals. |
| GitHub unavailable at export | Cloud could not verify access. The fleet history remains readable. Dashes in the GitHub totals mean the counts are unknown. Check access and make a new export before retiring Cloud. |
| Disconnected at export | The snapshot recorded no GitHub connection. |

## Synthetic examples

These full-page captures use synthetic version 1 exports rendered by the history command in an offline headless Chromium session with page scripts disabled. The expanded examples use the keyboard to open the device samples and repository list.

| Example | Desktop, 1280 px | Mobile, 390 px |
| --- | --- | --- |
| Connected with expanded details | [Light](screenshots/cloud-history-connected-1280-light.png) | |
| Stale with retained jobs | [Dark](screenshots/cloud-history-stale-1280-dark.png) | [Light, expanded](screenshots/cloud-history-stale-390-light.png) |
| GitHub unavailable with fleet history | | [Dark](screenshots/cloud-history-unavailable-390-dark.png) |
| Empty fleet and disconnected GitHub | | [Light](screenshots/cloud-history-empty-390-light.png) |
