---
status: accepted
---

# Upgrade takes over earlier outputs by Video code

ADR 0005 blocked every naming conflict. In practice the operator resubmits a better version of a finished title (洗版), and pre-SQLite subtitles without an owner block new media, so both cases failed with an artifact conflict. A new Media item whose cleaned output name contains a Video code now becomes an Upgrade: its new Job takes over the conflicting Artifact claims, and the earlier Job becomes a Superseded Job. The earlier Job's media and Transcription remain until the new Job delivers. The Upgrade reuses the earlier published translated subtitle, or else the earlier Transcription, and only falls back to full processing when neither exists. Unowned and ambiguous historical outputs are treated as earlier results in the same way.

The operator submits only better versions, so quality is not compared and the latest submission wins. A new Media item is still required: same-content resubmission stays a Duplicate submission, so a Superseded Job's media never replaces its upgrade. Conflicts still block when any owner has an Active Attempt (no cancellation race), or when the name has no Video code (two unrelated files that share a name must not overwrite each other). Takeover is not rolled back if the new Job fails; Manual retry of the new Job is the repair path. Reused subtitles keep the earlier version's timing; there is no Retranscription.

## Considered Options

- Add an Attempt to the earlier Job instead of creating a Job: rejected because one Job would then own two Media items, which breaks ADR 0002 and Duplicate submission.
- Reprocess the Upgrade fully: rejected because the operator accepts that subtitles are the same, and ASR/LLM work is costly.
- Adopt only unowned subtitles while still blocking Job-owned ones: rejected because it solves the migration problem but not 洗版.
