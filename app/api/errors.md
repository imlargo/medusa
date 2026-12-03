# Error codes

Every error the API answers with, as the `code` of its RFC 9457 problem. Generated from the declared errors; regenerate with `go test ./cmd/api/bootstrap -run TestErrorCatalog -update`.

| Code | Status | Kind | Message |
|---|---|---|---|
| `account.current_session_unknown` | 422 | failed_precondition | refresh the access token and try again |
| `account.email_change_too_soon` | 429 | resource_exhausted | a change of address was asked for a moment ago: wait a few minutes before asking again |
| `account.email_not_verified` | 403 | permission_denied | verify your email address to do this |
| `account.idempotency_key_with_password` | 400 | invalid | a request that carries a password cannot be sent with an Idempotency-Key |
| `account.invalid_credentials` | 401 | unauthenticated | invalid email or password |
| `account.invalid_sign_in_code` | 400 | invalid | the sign-in code is invalid or expired: start the sign-in again |
| `account.invalid_sign_in_start` | 400 | invalid | start the sign-in with a challenge, and to sign in or to link |
| `account.password_hash_failed` | 500 | internal | could not process the password |
| `account.provider_account_taken` | 409 | conflict | this provider account is already linked to another account |
| `account.provider_already_linked` | 409 | conflict | your account already has another account of this provider linked |
| `account.provider_email_unverified` | 403 | permission_denied | the provider did not verify an email address for this account: sign in with your password and link the provider from your account |
| `account.provider_not_linked` | 409 | conflict | an account with this email address exists: sign in with its password and link the provider from your account |
| `account.provider_unknown` | 404 | not_found | this sign-in provider is not available |
| `account.token_issue_failed` | 500 | internal | could not issue the session tokens |
| `account.wrong_password` | 400 | invalid | the current password is wrong |
| `auth.insufficient_scope` | 403 | permission_denied | this action is not allowed for these credentials |
| `auth.invalid_api_key` | 401 | unauthenticated | invalid API key |
| `auth.invalid_one_time_token` | 400 | invalid | the link is invalid, has expired or was already used |
| `auth.invalid_refresh_token` | 401 | unauthenticated | invalid or expired refresh token |
| `auth.invalid_ticket` | 401 | unauthenticated | invalid, expired or already used ticket |
| `auth.invalid_token` | 401 | unauthenticated | invalid or expired token |
| `auth.key_set_unavailable` | 503 | unavailable | the request could not be authenticated right now, retry later |
| `auth.malformed_credentials` | 401 | unauthenticated | the authorization header must be 'Bearer &lt;token&gt;' |
| `auth.missing_credentials` | 401 | unauthenticated | the authorization header is missing |
| `auth.permission_denied` | 403 | permission_denied | your role does not allow this action |
| `device.invalid_reply` | 503 | unavailable | the device answered with something that is not a reply |
| `device.ticket_with_idempotency_key` | 400 | invalid | a ticket cannot be requested with an Idempotency-Key: every request gets a new one |
| `device.users_only` | 403 | permission_denied | only a signed-in user has a device |
| `events.publish_failed` | 500 | internal | could not publish the event |
| `events.ticket_with_idempotency_key` | 400 | invalid | a ticket cannot be requested with an Idempotency-Key: every request gets a new one |
| `events.users_only` | 403 | permission_denied | only a signed-in user has an event stream |
| `identity.linked` | 409 | conflict | this provider account is already linked to a user |
| `identity.not_found` | 404 | not_found | this provider account is not linked to a user |
| `identity.provider_linked` | 409 | conflict | an account of this provider is already linked to the user |
| `oidc.invalid_callback` | 400 | invalid | the sign-in could not be completed: start it again |
| `oidc.provider_unavailable` | 503 | unavailable | the sign-in provider is not answering: try again |
| `oidc.sign_in_failed` | 401 | unauthenticated | the provider did not confirm the sign-in |
| `oidc.sign_in_refused` | 403 | permission_denied | the sign-in was not completed at the provider |
| `org.address_not_verified` | 403 | permission_denied | verify your email address before accepting the invitation |
| `org.already_member` | 409 | conflict | this user is already a member of the organization |
| `org.invitation_for_another_address` | 403 | permission_denied | this invitation was sent to another email address: sign in with the account of that address |
| `org.invitation_not_found` | 404 | not_found | this invitation does not exist, or was already answered |
| `org.last_owner` | 422 | failed_precondition | the organization needs an owner: make another member an owner first, or delete the organization |
| `org.member_not_found` | 404 | not_found | this user is not a member of the organization |
| `org.name_required` | 400 | invalid | the organization needs a name |
| `org.name_too_long` | 400 | invalid | the name of the organization is too long: 80 characters at most |
| `org.not_found` | 404 | not_found | the organization does not exist, or you are not a member of it |
| `org.role_not_allowed` | 403 | permission_denied | your role in the organization does not allow this change |
| `org.too_many_invitations` | 429 | resource_exhausted | the organization has too many invitations waiting: revoke some, or wait for them to be answered |
| `password.breached` | 400 | invalid | this password has appeared in a data breach: choose another one |
| `password.too_long` | 400 | invalid | the password must be at most 128 characters long |
| `password.too_short` | 400 | invalid | the password must be at least 12 characters long |
| `request.body_too_large` | 413 | too_large | the request body is too large |
| `request.idempotency_in_progress` | 409 | conflict | a request with this Idempotency-Key is still running |
| `request.idempotency_key_invalid` | 400 | invalid | the Idempotency-Key header must be at most 255 characters |
| `request.idempotency_key_reused` | 422 | failed_precondition | this Idempotency-Key was already used with a different request |
| `request.idempotency_not_replayable` | 409 | conflict | the request with this Idempotency-Key succeeded, but its response was not kept |
| `request.invalid_cursor` | 400 | invalid | the cursor is not valid: start again without one |
| `request.invalid_parameter` | 400 | invalid | a path or query parameter is invalid |
| `request.malformed_body` | 400 | invalid | the request body could not be parsed |
| `request.rate_limited` | 429 | resource_exhausted | rate limit exceeded |
| `request.validation_failed` | 400 | invalid | some fields are invalid |
| `server.canceled` | 499 | canceled | the request was canceled |
| `server.internal` | 500 | internal | an internal error occurred |
| `server.timeout` | 503 | unavailable | the request took too long, retry later |
| `session.not_found` | 404 | not_found | session not found |
| `user.email_taken` | 409 | conflict | a user with this email already exists |
| `user.not_found` | 404 | not_found | user not found |
| `ws.draining` | 503 | unavailable | the server is restarting: connect again |
| `ws.no_reply` | 503 | unavailable | the other end did not answer in time |
| `ws.not_connected` | 422 | failed_precondition | the other end is not connected |
| `ws.unavailable` | 503 | unavailable | connections on other servers cannot be reached right now |
