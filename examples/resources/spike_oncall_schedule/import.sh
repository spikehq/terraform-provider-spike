# Import an on-call schedule by its id (24 hexadecimal characters), the last
# part of the schedule's URL in the Spike dashboard. Its team, time zone and
# every layer are read from Spike.
#
# Terraform cannot represent a few dashboard-only rotation features (rotation
# gaps, or a layer with a fixed start or end date), and the Spike API does not
# report them, so changing a layer of a schedule that uses them would silently
# flatten those features. Manage such schedules in the dashboard.
terraform import spike_oncall_schedule.payments_primary 64b7e2a1c3d4e5f60718293a
