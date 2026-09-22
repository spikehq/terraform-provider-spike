# Import a service by its id (24 hexadecimal characters).
terraform import spike_service.checkout 6a1f0c2b9d8e7f6a5b4c3d2e

# Or by team id and the service's number within that team: the number at the
# end of the service's dashboard URL (/<team uid>/services/<number>). Use the
# team's 24-character id, not its short uid.
terraform import spike_service.checkout 64f1c2a9e4b0a1b2c3d4e5f6/7
