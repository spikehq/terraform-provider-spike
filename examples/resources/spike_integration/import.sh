# Import an integration by its id (24 hexadecimal characters). To find the id
# of an integration made in the dashboard, look it up by name with the
# spike_integration data source and output its id.
terraform import spike_integration.checkout_datadog 64f1c2a9e4b0a1b2c3d4e5f6

# The token, the 20 hexadecimal characters after /integrations/ in the
# integration's dashboard URL, is accepted too, and Terraform still stores only
# the id. But the token is a secret: Terraform prints the import id in its
# output, and the command lands in your shell history and CI logs. Use it only
# when you cannot get the id.
terraform import spike_integration.checkout_datadog 0a1b2c3d4e5f60718293
