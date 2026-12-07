# Transfers and tasks

Tasks shows file operations and their progress. Long-running work can continue while you browse elsewhere. Persistent operation history survives broker restarts; available pause and cancellation actions depend on the operation.

## Resumable uploads

Each selected upload appears in Tasks before its content starts transferring. Up to three files upload at the same time and the rest wait their turn; navigating to another folder does not change their destination. A multi-file upload reports one completion summary.

To resume an interrupted upload, select the same file again at the same destination. Cancelling discards the partial upload. Partial uploads also expire after seven days without activity; removing failed or interrupted upload history discards the saved progress.

## Undo the latest copy or move

The latest completed copy or move offers Undo in Tasks history for one hour. That deadline survives restarts. Transfers using Keep both are supported too.

A later accepted operation that changes user files clears the previous Undo set across all tabs. This includes delete, rename, uploads, editor saves, folder creation, permission changes and extraction. Failure or cancellation of the later operation does not restore the older set. Browsing, searching, previewing and downloading preserve it.

Copy Undo checks the copied files before removing them and reports conflicts if they have changed. Move Undo returns a folder with its current contents, including changes made afterward. Keep independent backups.

## Understand progress

Some tasks must count entries before a percentage is available. Delete first shows indeterminate progress, then completed/total items. Search results can be partial when a bound is reached. Cancellation is cooperative and may take time while an external tool or filesystem call returns.

Deletes start straight away instead of queuing behind copies, moves or extractions. So do quick transfers: copies or moves of up to 100 files (no folders) totalling 64 MiB or less, and moves that are a simple rename within one location on a local disk when nothing with the same name exists at the destination. Deleted and moved items leave the folder view as soon as the task is accepted. If the task fails or is cancelled, any items that remain reappear.

Video thumbnail generation appears in Tasks while it is queued or running. Ordinary image thumbnails are not listed as tasks.
