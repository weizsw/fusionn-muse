# Fusionn-Muse

Fusionn-Muse turns completed media downloads into processed videos with translated subtitles.

## Language

**Submission**:
A well-formed business request to accept source media into subtitle processing, with its own outcome before a Media item is resolved. It may be rejected, ignored, fail or be interrupted during preparation, or resolve to a new or existing Job.
_Avoid_: Job, Attempt

**Preparation run**:
One execution that resolves a Submission's input into a Media item and hands it off to a Job. A later Preparation run preserves the submitted input and the outcomes of earlier runs.
_Avoid_: Attempt, Job stage

**Job**:
One Media item accepted into the subtitle-processing pipeline, including all Attempts. A Job retains the same Job ID throughout its lifecycle.
_Avoid_: Trace, request

**Job ID**:
The globally unique correlation identifier for all activity belonging to one Job.
_Avoid_: Trace ID

**Video code**:
A human-readable catalogue identifier such as SNOS-411, used by operators to locate a Media item's Job. Different media versions may share a Video code, and changing an output name does not change the original media's Video code.
_Avoid_: Job ID, Media item identity

**Attempt**:
One execution of a Job. Manual retries, Translation retries, Retranslations, and Resumes are later Attempts that retain the Job ID.
_Avoid_: Retry as the name for the initial execution

**Manual retry**:
A manually requested retry of a failed Job execution, starting at its first incomplete stage. Retrying failed Retranslation preserves both its purpose and any prior completed Job outcome.
_Avoid_: Manual requeue, new Job, Retranslation

**Media item**:
A source media file identified primarily by a strong sampled-content signature, with the normalized filename as a fallback source key when content cannot be read. Different paths and filenames can identify the same Media item; the same normalized filename can identify different Media items when their signatures differ.
_Avoid_: Job, path identity, filename-only identity

**Retranslation**:
A manually requested Attempt that starts at translation using a Job's persisted Transcription.
_Avoid_: Manual retry, Retranscription

**Duplicate submission**:
A request to enqueue a Media item already owned by an existing Job. It always resolves to that Job and never creates another Job.
_Avoid_: Manual retry, new Job

**Upgrade**:
A new Media item with a Video code whose output name matches outputs of an earlier non-active Job, or historical outputs that no Job owns, and that is accepted as a better version of the same media. It creates a new Job that takes over those outputs and reuses the earlier translated subtitle or Transcription instead of repeating that work. Quality is not compared; the operator only submits better versions.
_Avoid_: Duplicate submission, Retranslation, 洗版 in code

**Superseded Job**:
An earlier Job whose outputs an Upgrade took over. It keeps its history, no longer owns any output, and accepts no further Attempts.
_Avoid_: Failed Job, deleted Job

**Translation retry**:
An automatic Attempt that resumes at translation using the Job's persisted Transcription.
_Avoid_: Retranscription, Manual retry

**Transcription**:
A durable source-language subtitle artifact produced from a Media item and used as the input to Translation retries and Retranslations.
_Avoid_: Translation, temporary subtitle

**Interrupted Job**:
A Job whose Attempt was running when the service stopped without recording a final outcome. It requires explicit operator recovery.
_Avoid_: Queued Job, automatically resumed Job, successful Job

**Resume**:
A manually requested Attempt for an interrupted Job execution, starting at its first incomplete stage while retaining the Job ID. Resuming interrupted Retranslation preserves any prior completed Job outcome.
_Avoid_: Manual retry, automatic retry

**Artifact claim**:
A Job's recorded ownership of an output path, retained across Attempts. It prevents another Media item's Job from reusing or replacing that output, except when an Upgrade takes it over; it does not prove that a stage completed or that the output exists.
_Avoid_: Stage checkpoint

**Stage checkpoint**:
Durable evidence that a Job stage completed successfully.
_Avoid_: Attempt, temporary output

**Queue**:
The durable set of Attempt stages waiting to run. A multi-stage Attempt can return to pending state between stage claims without becoming a new Attempt.
_Avoid_: Active Job, Job history

**Active Attempt**:
An Attempt that is queued or running.
_Avoid_: Active Job, completed Attempt

**Terminal Job**:
A Job whose ordinary processing outcome is completed or failed.
_Avoid_: Interrupted Job, Active Attempt

**Sufficient Chinese subtitle coverage**:
Existing Chinese subtitle-like text present in separated portions of a video's main content, enough to make transcription and translation unnecessary. Text confined to one portion does not qualify.
_Avoid_: Chinese text detected


## Processing model

- A normal Job uses one durable Attempt from its first runnable stage through delivery. Stage handoffs update that Attempt instead of creating another one.
- Transcription and Translation have independent FIFO lanes. Each lane runs at most one operation, and the two lanes may overlap.
- Preparation, file movement, delivery, and light-media work run outside the heavy lanes and may run concurrently.
- An automatic Translation retry is a later Attempt. Its delay is persisted outside the Translation lane, so other eligible Translation work may run while it waits.
- Exhausted Transcription or Translation failures move unfinished media from `processing` to `failed`. Intermediate Translation failures do not move media. A failed Retranslation of a completed Job preserves its delivered media.
