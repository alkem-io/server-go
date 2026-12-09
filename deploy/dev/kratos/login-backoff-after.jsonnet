function(ctx)
  local headers = ctx.request_headers;
  {
    identity_id: ctx.identity.id,
    email: ctx.identity.traits.email,
    client_ip: if "True-Client-Ip" in headers then headers["True-Client-Ip"][0] else "",
  }
