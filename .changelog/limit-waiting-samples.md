### Fixed

- Each fetch priority and the peer lookups keep the newest 500,000 waiting orders, discarding the oldest beyond that bound and cutting an existing larger backlog down to it at the first start; sampled fetches are the lane that reaches it.
