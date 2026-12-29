Feature: Admin REST API
  As an administrator or auditor
  I want to manage conversations across all users via REST API
  So that I can perform administrative tasks and audits

  Background:
    Given I am authenticated as admin user "alice"
    And there is a conversation owned by "bob" with title "Bob's Conversation"
    And set "bobConversationId" to "${conversationId}"
    And there is a conversation owned by "alice" with title "Alice's Conversation"
    And set "aliceConversationId" to "${conversationId}"

  # Serial today only because this feature shares the serial admin runner; this scenario only asserts a minimum count on a global list and appears parallel-safe after user/client isolation.
  Scenario: Admin can list all conversations across users
    When I call GET "/v1/admin/conversations"
    Then the response status should be 200
    And the response should contain at least 2 conversations

  # Serial today only because this feature shares the serial admin runner; the scenario uses only scenario-local conversations.
  Scenario: Admin can sort conversations by updatedAt
    Given I set conversation "${bobConversationId}" timestamps to createdAt "2026-01-01T10:00:00Z" and updatedAt "2026-01-04T10:00:00Z"
    And I set conversation "${aliceConversationId}" timestamps to createdAt "2026-01-02T10:00:00Z" and updatedAt "2026-01-03T10:00:00Z"
    When I call GET "/v1/admin/conversations?sort=updatedAt&direction=desc"
    Then the response status should be 200
    And the response body "data[0].id" should be "${bobConversationId}"
    And the response body "data[1].id" should be "${aliceConversationId}"

  # Serial today only because this feature shares the serial admin runner; this scenario scopes the query to the scenario-local user ID and appears parallel-safe.
  Scenario: Admin can filter conversations by userId
    When I call GET "/v1/admin/conversations?userId=bob"
    Then the response status should be 200
    And the response should contain at least 1 conversation
    And all conversations should have ownerUserId "bob"

  # Serial today only because this feature shares the serial admin runner; this scenario only checks that at least one archived conversation is visible and appears parallel-safe.
  Scenario: Admin can view archived conversations with archived=include
    Given the conversation owned by "bob" is deleted
    When I call GET "/v1/admin/conversations?archived=include"
    Then the response status should be 200
    And the response should contain at least 1 conversations that are archived

  # Serial today only because this feature shares the serial admin runner; this scenario filters to archived records and appears parallel-safe.
  Scenario: Admin can filter by archived=only
    Given the conversation owned by "bob" is deleted
    When I call GET "/v1/admin/conversations?archived=only"
    Then the response status should be 200
    And all conversations should be archived

  # Serial today only because this feature shares the serial admin runner; this scenario reads one scenario-local conversation by ID and appears parallel-safe.
  Scenario: Admin can get any conversation including archived
    Given the conversation owned by "bob" is deleted
    When I call GET "/v1/admin/conversations/${bobConversationId}"
    Then the response status should be 200
    And the response body field "archived" should be "true"

  # Serial today only because this feature shares the serial admin runner; this scenario inspects children for one scenario-local root conversation and appears parallel-safe.
  Scenario: Admin can list child conversations for any conversation
    Given I am authenticated as user "bob"
    And set "parentConversationId" to "${bobConversationId}"
    And set "childConversationId" to "00000000-0000-0000-0000-eeeeeeeeeeee"
    When I call POST "/v1/conversations/${childConversationId}/entries" with body:
    """
    {
      "channel": "HISTORY",
      "contentType": "history",
      "startedByConversationId": "${parentConversationId}",
      "content": [
        {
          "role": "USER",
          "text": "Admin-visible child task"
        }
      ]
    }
    """
    Then the response status should be 201
    Given I am authenticated as admin user "alice"
    When I call GET "/v1/admin/conversations/${bobConversationId}/children?limit=200"
    Then the response status should be 200
    And the response should contain 1 conversation
    And the response body "data[0].id" should be "${childConversationId}"
    And the response body "data[0].startedByConversationId" should be "${bobConversationId}"

  # Serial today only because this feature shares the serial admin runner; this scenario archives one scenario-local conversation by ID and appears parallel-safe.
  Scenario: Admin can archive any conversation
    When I call PATCH "/v1/admin/conversations/${bobConversationId}" with body:
    """
    {
      "archived": true,
      "justification": "Test archive"
    }
    """
    Then the response status should be 200
    And set "conversationId" to "${bobConversationId}"
    And the conversation should be archived

  # Serial today only because this feature shares the serial admin runner; this scenario unarchives one scenario-local conversation by ID and appears parallel-safe.
  Scenario: Admin can unarchive an archived conversation
    Given the conversation owned by "bob" is deleted
    When I call PATCH "/v1/admin/conversations/${bobConversationId}" with body:
    """
    {
      "archived": false,
      "justification": "Test unarchive"
    }
    """
    Then the response status should be 200
    And set "conversationId" to "${bobConversationId}"
    And the conversation should not be archived

  # Serial today only because this feature shares the serial admin runner; this scenario only mutates one scenario-local fork tree and appears parallel-safe.
  Scenario: Admin archiving a fork archives all conversations in the group
    Given I am authenticated as user "bob"
    And I call POST "/v1/conversations/${bobConversationId}/entries" with body:
    """
    {
      "contentType": "message",
      "content": [{"type": "text", "text": "Entry to fork at"}]
    }
    """
    And set "forkEntryId" to "${response.body.id}"
    And I fork conversation "${bobConversationId}" at entry "${forkEntryId}" with request:
    """
    {}
    """
    And set "forkConversationId" to "${forkedConversationId}"
    Given I am authenticated as admin user "alice"
    When I call PATCH "/v1/admin/conversations/${forkConversationId}" with body:
    """
    {
      "archived": true,
      "justification": "Test fork archive"
    }
    """
    Then the response status should be 200
    # Both the fork and the root should be archived (same conversation group)
    And set "conversationId" to "${forkConversationId}"
    And the conversation should be archived
    And set "conversationId" to "${bobConversationId}"
    And the conversation should be archived

  # Serial today only because this feature shares the serial admin runner; this scenario only mutates one scenario-local fork tree and appears parallel-safe.
  Scenario: Admin archiving the root archives all conversations in the group
    Given I am authenticated as user "bob"
    And I call POST "/v1/conversations/${bobConversationId}/entries" with body:
    """
    {
      "contentType": "message",
      "content": [{"type": "text", "text": "Entry to fork at"}]
    }
    """
    And set "forkEntryId" to "${response.body.id}"
    And I fork conversation "${bobConversationId}" at entry "${forkEntryId}" with request:
    """
    {}
    """
    And set "forkConversationId" to "${forkedConversationId}"
    Given I am authenticated as admin user "alice"
    When I call PATCH "/v1/admin/conversations/${bobConversationId}" with body:
    """
    {
      "archived": true,
      "justification": "Test root archive"
    }
    """
    Then the response status should be 200
    # Both the root and the fork should be archived (same conversation group)
    And set "conversationId" to "${bobConversationId}"
    And the conversation should be archived
    And set "conversationId" to "${forkConversationId}"
    And the conversation should be archived

  # Serial today only because this feature shares the serial admin runner; this scenario only unarchives one scenario-local fork tree and appears parallel-safe.
  Scenario: Admin unarchiving via fork ID unarchives all conversations in the group
    Given I am authenticated as user "bob"
    And I call POST "/v1/conversations/${bobConversationId}/entries" with body:
    """
    {
      "contentType": "message",
      "content": [{"type": "text", "text": "Entry to fork at"}]
    }
    """
    And set "forkEntryId" to "${response.body.id}"
    And I fork conversation "${bobConversationId}" at entry "${forkEntryId}" with request:
    """
    {}
    """
    And set "forkConversationId" to "${forkedConversationId}"
    Given I am authenticated as admin user "alice"
    And I call PATCH "/v1/admin/conversations/${forkConversationId}" with body:
    """
    {
      "archived": true,
      "justification": "Test fork archive before unarchive"
    }
    """
    And the response status should be 200
    When I call PATCH "/v1/admin/conversations/${forkConversationId}" with body:
    """
    {
      "archived": false,
      "justification": "Test fork unarchive"
    }
    """
    Then the response status should be 200
    # Both the fork and the root should be unarchived (same conversation group)
    And set "conversationId" to "${forkConversationId}"
    And the conversation should not be archived
    And set "conversationId" to "${bobConversationId}"
    And the conversation should not be archived

  # Serial today only because this feature shares the serial admin runner; this scenario checks one scenario-local no-op unarchive and appears parallel-safe.
  Scenario: Unarchiving an already-active conversation returns conflict
    When I call PATCH "/v1/admin/conversations/${aliceConversationId}" with body:
    """
    {
      "archived": false,
      "justification": "Test unarchive"
    }
    """
    Then the response status should be 409

  # Serial today only because this feature shares the serial admin runner; this scenario only checks that the auditor can read the global list and appears parallel-safe.
  Scenario: Auditor can list conversations across users
    Given I am authenticated as auditor user "charlie"
    When I call GET "/v1/admin/conversations"
    Then the response status should be 200
    And the response should contain at least 1 conversation

  # Serial today only because this feature shares the serial admin runner; this scenario reads one scenario-local conversation by ID and appears parallel-safe.
  Scenario: Auditor can view any conversation
    Given I am authenticated as auditor user "charlie"
    When I call GET "/v1/admin/conversations/${bobConversationId}"
    Then the response status should be 200

  # Serial today only because this feature shares the serial admin runner; this scenario reads one scenario-local conversation by ID and appears parallel-safe.
  Scenario: Admin conversation payload exposes clientId
    When I call GET "/v1/admin/conversations/${bobConversationId}"
    Then the response status should be 200
    And the response body field "clientId" should not be null

  # Serial today only because this feature shares the serial admin runner; this scenario is an authorization check against one scenario-local conversation and appears parallel-safe.
  Scenario: Auditor receives 403 Forbidden on archive operation
    Given I am authenticated as auditor user "charlie"
    When I call PATCH "/v1/admin/conversations/${bobConversationId}" with body:
    """
    {
      "archived": true,
      "justification": "Test archive"
    }
    """
    Then the response status should be 403

  # Serial today only because this feature shares the serial admin runner; this scenario is an authorization check against one scenario-local conversation and appears parallel-safe.
  Scenario: Auditor receives 403 Forbidden on unarchive operation
    Given I am authenticated as auditor user "charlie"
    And the conversation owned by "bob" is deleted
    When I call PATCH "/v1/admin/conversations/${bobConversationId}" with body:
    """
    {
      "archived": false,
      "justification": "Test unarchive"
    }
    """
    Then the response status should be 403

  # Serial today only because this feature shares the serial admin runner; this scenario is a pure authorization check and appears parallel-safe.
  Scenario: Non-admin user receives 403 Forbidden on all admin endpoints
    Given I am authenticated as user "bob"
    When I call GET "/v1/admin/conversations"
    Then the response status should be 403

  # Serial today only because this feature shares the serial admin runner; the audit record is matched to this request through its X-Request-ID.
  Scenario: Justification is logged when provided
    When I call GET "/v1/admin/conversations?justification=Support+ticket+1234"
    Then the response status should be 200
    And the admin audit log for the last response should contain "path=/v1/admin/conversations"
    And the admin audit log for the last response should contain "Support ticket 1234"

  Scenario: Admin audit record identifies the caller, role and target without copying content
    Given the conversation owned by "bob" has an entry "Secret entry text"
    When I call GET "/v1/admin/conversations/${bobConversationId}/entries?justification=case-42"
    Then the response status should be 200
    And the admin audit log for the last response should record caller "alice"
    And the admin audit log for the last response should contain "role=admin"
    And the admin audit log for the last response should contain "path=/v1/admin/conversations/${bobConversationId}/entries"
    And the admin audit log for the last response should contain "status=200"
    And the admin audit log for the last response should not contain "Secret entry text"

  Scenario: Auditor reads are recorded with the auditor role
    Given I am authenticated as auditor user "charlie"
    When I call GET "/v1/admin/conversations/${bobConversationId}"
    Then the response status should be 200
    And the admin audit log for the last response should record caller "charlie"
    And the admin audit log for the last response should contain "role=auditor"

  Scenario: Denied non-admin attempt is recorded as role none
    Given I am authenticated as user "bob"
    When I call GET "/v1/admin/conversations/${bobConversationId}"
    Then the response status should be 403
    And the admin audit log for the last response should record caller "bob"
    And the admin audit log for the last response should contain "role=none"
    And the admin audit log for the last response should contain "status=403"

  # Serial today only because this feature shares the serial admin runner; this scenario reads entries for one scenario-local conversation and appears parallel-safe.
  Scenario: Admin can get entries from any conversation
    Given the conversation owned by "bob" has an entry "Test entry"
    When I call GET "/v1/admin/conversations/${bobConversationId}/entries"
    Then the response status should be 200
    And the response should contain at least 1 items

  Scenario: Admin can list the entry tail and page backward
    Given I am authenticated as user "bob"
    And set "conversationId" to "${bobConversationId}"
    And the conversation has 4 entries
    Given I am authenticated as admin user "alice"
    When I call GET "/v1/admin/conversations/${bobConversationId}/entries?tail=true&limit=2"
    Then the response status should be 200
    And the response should contain 2 entries
    And entry at index 0 should have content "Entry 3"
    And entry at index 1 should have content "Entry 4"
    And the response should have a beforeCursor
    And set "adminBeforeCursor" to the json response field "beforeCursor"
    When I call GET "/v1/admin/conversations/${bobConversationId}/entries?beforeCursor=${adminBeforeCursor}&limit=2"
    Then the response status should be 200
    And the response should contain 2 entries
    And entry at index 0 should have content "Entry 1"
    And entry at index 1 should have content "Entry 2"
    And the response should have an afterCursor

  Scenario: Admin rejects a malformed beforeCursor
    When I call GET "/v1/admin/conversations/${bobConversationId}/entries?beforeCursor=not-a-uuid"
    Then the response status should be 400

  Scenario: Admin rejects a malformed afterCursor
    When I call GET "/v1/admin/conversations/${bobConversationId}/entries?afterCursor=not-a-uuid"
    Then the response status should be 400
    And the response body field "error" should contain "afterCursor"

  Scenario: Admin rejects a malformed upToEntryId
    When I call GET "/v1/admin/conversations/${bobConversationId}/entries?upToEntryId=not-a-uuid"
    Then the response status should be 400
    And the response body field "error" should contain "upToEntryId"

  Scenario: Admin rejects an invalid entry channel
    When I call GET "/v1/admin/conversations/${bobConversationId}/entries?channel=invalid"
    Then the response status should be 400
    And the response body field "error" should be "invalid channel"

  # Serial today only because this feature shares the serial admin runner; this scenario reads context entries for one scenario-local conversation and appears parallel-safe.
  Scenario: Admin can get context channel entries from any conversation
    # Create context entries as an agent (which sets clientId).
    # Agent auth defaults to user "alice", so use alice's conversation.
    Given I am authenticated as agent with API key "test-agent-key"
    And set "conversationId" to "${aliceConversationId}"
    When I append an entry with content "Agent memory" and channel "CONTEXT" and contentType "test.v1"
    Then the response status should be 201
    # Now query as admin - should see the context entry without clientId filtering
    Given I am authenticated as admin user "alice"
    When I call GET "/v1/admin/conversations/${aliceConversationId}/entries?channel=context"
    Then the response status should be 200
    And the response should contain at least 1 items

  # Serial today only because this feature shares the serial admin runner; this scenario reads entries for one scenario-local conversation and appears parallel-safe.
  Scenario: Admin can bound context entries by entry id
    Given I am authenticated as agent with API key "test-agent-key"
    And set "conversationId" to "${aliceConversationId}"
    And the conversation has a context entry "Admin context before bound" with epoch 1 and contentType "test.v1"
    And the conversation has an entry "Admin history bound"
    When I call GET "/v1/conversations/${aliceConversationId}/entries?channel=history"
    Then the response status should be 200
    And set "adminBoundEntryId" to the json response field "data[0].id"
    And the conversation has a context entry "Admin context after bound" with epoch 1 and contentType "test.v1"
    Given I am authenticated as admin user "alice"
    When I call GET "/v1/admin/conversations/${aliceConversationId}/entries?channel=context&epoch=1&upToEntryId=${adminBoundEntryId}"
    Then the response status should be 200
    And the response should contain 1 entry
    And entry at index 0 should have content "Admin context before bound"

  # Serial today only because this feature shares the serial admin runner; this scenario reads a single entry by ID and appears parallel-safe.
  Scenario: Admin can get any entry by ID
    Given the conversation owned by "bob" has an entry "Test entry for ID lookup"
    When I call GET "/v1/admin/conversations/${bobConversationId}/entries"
    Then the response status should be 200
    And set "testEntryId" to the json response field "data[0].id"
    # Now fetch that entry directly by ID
    When I call GET "/v1/admin/entries/${testEntryId}"
    Then the response status should be 200
    And the response body should contain json:
      """
      {
        "id": "${testEntryId}",
        "content": [{"role": "USER", "text": "Test entry for ID lookup"}]
      }
      """

  # Serial today only because this feature shares the serial admin runner; this scenario tests 404 for non-existent entry and appears parallel-safe.
  Scenario: Admin get entry by ID returns 404 for non-existent entry
    When I call GET "/v1/admin/entries/00000000-0000-0000-0000-000000000000"
    Then the response status should be 404

  # Serial today only because this feature shares the serial admin runner; this scenario tests auditor access to entry by ID and appears parallel-safe.
  Scenario: Auditor can get any entry by ID
    Given the conversation owned by "bob" has an entry "Auditor test entry"
    When I call GET "/v1/admin/conversations/${bobConversationId}/entries"
    Then the response status should be 200
    And set "auditorEntryId" to the json response field "data[0].id"
    # Switch to auditor role
    Given I am authenticated as auditor user "charlie"
    When I call GET "/v1/admin/entries/${auditorEntryId}"
    Then the response status should be 200
    And the response body should contain json:
      """
      {
        "id": "${auditorEntryId}",
        "content": [{"role": "USER", "text": "Auditor test entry"}]
      }
      """

  # Serial today only because this feature shares the serial admin runner; this scenario reads memberships for one scenario-local conversation and appears parallel-safe.
  Scenario: Admin can get memberships for any conversation
    When I call GET "/v1/admin/conversations/${bobConversationId}/memberships"
    Then the response status should be 200
    And the response should contain at least 1 memberships

  # Serial today only because this feature shares the serial admin runner; this scenario searches for a scenario-unique marker and appears parallel-safe.
  @requires-sqlite-fts5
  Scenario: Admin can perform system-wide semantic search
    Given the conversation owned by "bob" has an entry "Searchable content"
    When I call POST "/v1/admin/conversations/search" with body:
    """
    {
      "query": "Searchable"
    }
    """
    Then the response status should be 200
    And the response should contain at least 1 items

  # Serial today only because this feature shares the serial admin runner; this scenario scopes the search to the scenario-local user ID and appears parallel-safe.
  @requires-sqlite-fts5
  Scenario: Admin search can filter by userId
    Given the conversation owned by "bob" has an entry "Bob's entry"
    Given the conversation owned by "alice" has an entry "Alice's entry"
    When I call POST "/v1/admin/conversations/search" with body:
    """
    {
      "query": "entry",
      "userId": "bob"
    }
    """
    Then the response status should be 200
    And all search results should have conversation owned by "bob"

  # Serial today only because this feature shares the serial admin runner; this scenario searches for a scenario-unique marker and appears parallel-safe.
  @requires-sqlite-fts5
  Scenario: Admin search can include deleted conversations when requested
    Given the conversation owned by "bob" has an entry "Deleted-only search marker"
    And the conversation owned by "bob" is deleted
    When I call POST "/v1/admin/conversations/search" with body:
    """
    {
      "query": "Deleted-only search marker",
      "includeArchived": false
    }
    """
    Then the response status should be 200
    And the response should contain 0 items
    When I call POST "/v1/admin/conversations/search" with body:
    """
    {
      "query": "Deleted-only search marker",
      "includeArchived": true
    }
    """
    Then the response status should be 200
    And the response should contain at least 1 items

  # Serial today only because this feature shares the serial admin runner; this scenario paginates over scenario-unique search markers and appears parallel-safe.
  @requires-sqlite-fts5
  Scenario: Admin search supports afterCursor pagination
    Given the conversation owned by "bob" has an entry "Admin cursor marker one"
    Given the conversation owned by "alice" has an entry "Admin cursor marker two"
    When I call POST "/v1/admin/conversations/search" with body:
    """
    {
      "query": "Admin cursor marker",
      "limit": 1
    }
    """
    Then the response status should be 200
    And the response should have an afterCursor
    And set "adminSearchCursor" to the json response field "afterCursor"
    When I call POST "/v1/admin/conversations/search" with body:
    """
    {
      "query": "Admin cursor marker",
      "limit": 1,
      "afterCursor": "${adminSearchCursor}"
    }
    """
    Then the response status should be 200

  # Serial today only because this feature shares the serial admin runner; this scenario reads one scenario-local conversation by ID and appears parallel-safe.
  Scenario: Admin conversation response contains conversationGroupId
    When I call GET "/v1/admin/conversations/${bobConversationId}"
    Then the response status should be 200
    And the response body field "conversationGroupId" should not be null

  # Serial today only because this feature shares the serial admin runner; this scenario reads memberships for one scenario-local conversation and appears parallel-safe.
  Scenario: Admin membership response contains conversationId
    When I call GET "/v1/admin/conversations/${bobConversationId}/memberships"
    Then the response status should be 200
    And the response should contain at least 1 memberships
    And the response body "data[0].conversationId" should be "${bobConversationId}"
    And the response body should not contain "conversationGroupId"

  # Serial today only because this feature shares the serial admin runner; this scenario scopes latest-fork mode to the scenario-local user ID and appears parallel-safe.
  Scenario: Admin can list conversations with mode=latest-fork
    # First authenticate as bob to create an entry
    Given I am authenticated as user "bob"
    And I call POST "/v1/conversations/${bobConversationId}/entries" with body:
    """
    {
      "contentType": "message",
      "content": [{"type": "text", "text": "First entry"}]
    }
    """
    And set "firstEntryId" to "${response.body.id}"
    And I fork conversation "${bobConversationId}" at entry "${firstEntryId}" with request:
    """
    {}
    """
    And set "forkConversationId" to "${forkedConversationId}"
    # Add an entry to the fork to make it the most recently updated
    And I call POST "/v1/conversations/${forkConversationId}/entries" with body:
    """
    {
      "contentType": "message",
      "content": [{"type": "text", "text": "Fork entry"}]
    }
    """
    # Now switch back to admin to test the admin API
    Given I am authenticated as admin user "alice"
    When I call GET "/v1/admin/conversations?mode=latest-fork&userId=bob"
    Then the response status should be 200
    And the response should contain 1 conversation
    And the response body "data[0].id" should be "${forkConversationId}"

  # Serial required: this scenario asserts the exact global latest-fork result set across users, so concurrent scenarios can change both the count and ordering.
  Scenario: Admin latest-fork returns one conversation per group across users
    Given I am authenticated as user "bob"
    And I call POST "/v1/conversations/${bobConversationId}/entries" with body:
    """
    {
      "contentType": "message",
      "content": [{"type": "text", "text": "First entry"}]
    }
    """
    And set "firstEntryId" to "${response.body.id}"
    And I fork conversation "${bobConversationId}" at entry "${firstEntryId}" with request:
    """
    {}
    """
    And set "forkConversationId" to "${forkedConversationId}"
    And I call POST "/v1/conversations/${forkConversationId}/entries" with body:
    """
    {
      "contentType": "message",
      "content": [{"type": "text", "text": "Fork entry"}]
    }
    """
    Given I am authenticated as admin user "alice"
    When I call GET "/v1/admin/conversations?mode=latest-fork"
    Then the response status should be 200
    And the response should contain 2 conversations
    And the response body "data[0].id" should be "${forkConversationId}"
    And the response body "data[1].id" should be "${aliceConversationId}"

  # Serial today only because this feature shares the serial admin runner; this scenario scopes latest-fork mode to the scenario-local user ID and appears parallel-safe.
  Scenario: Admin latest-fork honors deleted filters within a fork tree
    Given I am authenticated as user "bob"
    And I call POST "/v1/conversations/${bobConversationId}/entries" with body:
    """
    {
      "contentType": "message",
      "content": [{"type": "text", "text": "First entry"}]
    }
    """
    And set "firstEntryId" to "${response.body.id}"
    And I fork conversation "${bobConversationId}" at entry "${firstEntryId}" with request:
    """
    {}
    """
    And set "forkConversationId" to "${forkedConversationId}"
    And I call POST "/v1/conversations/${forkConversationId}/entries" with body:
    """
    {
      "contentType": "message",
      "content": [{"type": "text", "text": "Fork entry"}]
    }
    """
    And I archive conversation "${forkConversationId}" directly in storage
    Given I am authenticated as admin user "alice"
    When I call GET "/v1/admin/conversations?mode=latest-fork&userId=bob"
    Then the response status should be 200
    And the response should contain 1 conversation
    And the response body "data[0].id" should be "${bobConversationId}"
    When I call GET "/v1/admin/conversations?mode=latest-fork&userId=bob&archived=include"
    Then the response status should be 200
    And the response should contain 1 conversation
    And the response body "data[0].id" should be "${forkConversationId}"
    When I call GET "/v1/admin/conversations?mode=latest-fork&userId=bob&archived=only"
    Then the response status should be 200
    And the response should contain 1 conversation
    And the response body "data[0].id" should be "${forkConversationId}"

  # Serial today only because this feature shares the serial admin runner; this scenario scopes roots mode to the scenario-local user ID and appears parallel-safe.
  Scenario: Admin can list conversations with mode=roots
    # First authenticate as bob to create an entry and fork
    Given I am authenticated as user "bob"
    And I call POST "/v1/conversations/${bobConversationId}/entries" with body:
    """
    {
      "contentType": "message",
      "content": [{"type": "text", "text": "First entry"}]
    }
    """
    And set "firstEntryId" to "${response.body.id}"
    And I fork conversation "${bobConversationId}" at entry "${firstEntryId}" with request:
    """
    {}
    """
    And set "forkConversationId" to "${forkedConversationId}"
    # Now switch back to admin to test the admin API
    Given I am authenticated as admin user "alice"
    When I call GET "/v1/admin/conversations?mode=roots&userId=bob"
    Then the response status should be 200
    And the response should contain 1 conversation
    And the response body "data[0].id" should be "${bobConversationId}"

  # Serial today only because this feature shares the serial admin runner; this scenario scopes all mode to the scenario-local user ID and appears parallel-safe.
  Scenario: Admin can list conversations with mode=all
    Given I am authenticated as user "bob"
    And I call POST "/v1/conversations/${bobConversationId}/entries" with body:
    """
    {
      "contentType": "message",
      "content": [{"type": "text", "text": "First entry"}]
    }
    """
    And set "firstEntryId" to "${response.body.id}"
    And I fork conversation "${bobConversationId}" at entry "${firstEntryId}" with request:
    """
    {}
    """
    And set "forkConversationId" to "${forkedConversationId}"
    Given I am authenticated as admin user "alice"
    When I call GET "/v1/admin/conversations?mode=all&userId=bob"
    Then the response status should be 200
    And the response should contain 2 conversations
    And the response body "data[0].id" should be "${forkConversationId}"
    And the response body "data[1].id" should be "${bobConversationId}"

  # Serial today only because this feature shares the serial admin runner; this scenario lists forks for one scenario-local conversation tree and appears parallel-safe.
  Scenario: Admin can list forks for any conversation
    # First authenticate as bob to create entries and forks
    Given I am authenticated as user "bob"
    And I call POST "/v1/conversations/${bobConversationId}/entries" with body:
    """
    {
      "contentType": "message",
      "content": [{"type": "text", "text": "First entry"}]
    }
    """
    And set "firstEntryId" to "${response.body.id}"
    And I call POST "/v1/conversations/${bobConversationId}/entries" with body:
    """
    {
      "contentType": "message",
      "content": [{"type": "text", "text": "Second entry"}]
    }
    """
    And set "secondEntryId" to "${response.body.id}"
    And I fork conversation "${bobConversationId}" at entry "${secondEntryId}" with request:
    """
    {}
    """
    And set "fork1Id" to "${forkedConversationId}"
    And I fork conversation "${bobConversationId}" at entry "${secondEntryId}" with request:
    """
    {}
    """
    And set "fork2Id" to "${forkedConversationId}"
    # Now switch back to admin to test the admin API
    Given I am authenticated as admin user "alice"
    # Request a leaf: the snapshot must still include the complete group and
    # fork points visible along this selected path.
    When I call GET "/v1/admin/conversations/${fork1Id}/forks"
    Then the response status should be 200
    And the response body "conversationIds" should have 3 items
    And the response body "forkPoints" should have 1 item
    And the response body field "forkPoints[0].entryId" should not be null
    And the response body "forkPoints[0].options" should have 3 items
    And the response body should contain "${bobConversationId}"
    And the response body should contain "${fork1Id}"
    And the response body should contain "${fork2Id}"

  # Serial today only because this feature shares the serial admin runner; this scenario lists forks for one scenario-local conversation tree and appears parallel-safe.
  Scenario: Auditor can list forks for any conversation
    # First authenticate as bob to create an entry and fork
    Given I am authenticated as user "bob"
    And I call POST "/v1/conversations/${bobConversationId}/entries" with body:
    """
    {
      "contentType": "message",
      "content": [{"type": "text", "text": "Entry for auditor test"}]
    }
    """
    And set "entryId" to "${response.body.id}"
    And I fork conversation "${bobConversationId}" at entry "${entryId}" with request:
    """
    {}
    """
    # Now switch to auditor to test access
    Given I am authenticated as auditor user "charlie"
    When I call GET "/v1/admin/conversations/${bobConversationId}/forks"
    Then the response status should be 200
    And the response body "conversationIds" should have 2 items
    And the response body "forkPoints" should have 1 item

  # Serial today only because this feature shares the serial admin runner; this scenario is a pure authorization check and appears parallel-safe.
  Scenario: Non-admin user receives 403 Forbidden on admin forks endpoint
    Given I am authenticated as user "bob"
    When I call GET "/v1/admin/conversations/${bobConversationId}/forks"
    Then the response status should be 403

  # Serial today only because this feature shares the serial admin runner; this scenario only checks that the request succeeds with a justification parameter and appears parallel-safe.
  Scenario: Admin forks justification is logged
    When I call GET "/v1/admin/conversations/${bobConversationId}/forks?justification=Investigating+fork+history"
    Then the response status should be 200
    And the admin audit log for the last response should contain "path=/v1/admin/conversations/${bobConversationId}/forks"
    And the admin audit log for the last response should contain "Investigating fork history"

  Scenario: Unauthenticated admin request is audited as role none with no content
    Given I am not authenticated
    When I call GET "/v1/admin/conversations"
    Then the response status should be 401
    And the admin audit log for the last response should contain "role=none"
    And the admin audit log for the last response should contain "status=401"
