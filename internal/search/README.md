# Search maintenance

**Memory housekeeping** reports counts for multi-part originals and saved
passage vectors. A missing status means coverage is unknown. Topic controls
manage only shared Topic work. Heading maintenance runs independently in both
private and shared spaces.

Each pass reserves one PostgreSQL session and selects up to 20 items.
Up to five slots follow a separate retry cursor so inaccessible originals
cannot occupy every retry slot indefinitely. Historical
review can send an entire authorized original to the configured Remember model,
even if it appears to have a title. The historical worker binds each request
to one leased item and sends only its ordered passages. The model returns one
heading choice. An echoed item ID invalidates the response. A completed decision or skip survives
restart. Missing vectors use the saved decision. Provider calls occur outside
transactions. Each complete item becomes searchable at commit. Inspect
protected heading diagnostics for failed preparation and stale publication.
Ordinary search continues during repair. Automatic retries stop after five
failed attempts. A provider response with `credit_balance_exhausted` stops
retries immediately for that item. Restoring credit alone does not resume it.
Recovery requires a separate administrative action. Verify permissions and the active contract before recovery.
