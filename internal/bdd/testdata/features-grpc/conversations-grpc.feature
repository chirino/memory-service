Feature: Conversations gRPC API
  As a client of the memory service
  I want to manage conversations via gRPC
  So that I can create, list, get, and archive conversations using gRPC

  Background:
    Given I am authenticated as user "alice"

  Scenario: Call SystemService.GetHealth via gRPC
    When I send gRPC request "SystemService/GetHealth" with body:
    """
    {}
    """
    Then the gRPC response field "status" should be "ok"
    And the gRPC response text should match text proto:
    """
    status: "ok"
    """

  Scenario: Create a conversation via gRPC
    When I send gRPC request "ConversationsService/CreateConversation" with body:
    """
    title: "My First Conversation"
    """
    Then the gRPC response should not have an error
    And the gRPC response field "id" should not be null
    And the gRPC response field "title" should be "My First Conversation"
    And the gRPC response field "ownerUserId" should be "alice"
    And the gRPC response field "accessLevel" should be "OWNER"
    And the gRPC response text should match text proto:
    """
    id: "${response.body.id | base64_to_hex_string}"
    title: "My First Conversation"
    owner_user_id: "alice"
    access_level: OWNER
    """

  Scenario: Create a conversation with a client-supplied ID via gRPC
    When I send gRPC request "ConversationsService/CreateConversation" with body:
    """
    id: "external-session/thread:42"
    title: "Conversation with deterministic ID"
    """
    Then the gRPC response should not have an error
    And the gRPC response field "id" should be "external-session/thread:42"
    And the gRPC response field "title" should be "Conversation with deterministic ID"
    And the gRPC response field "ownerUserId" should be "alice"
    And the gRPC response field "accessLevel" should be "OWNER"

  Scenario: Reject an empty client-supplied conversation ID via gRPC
    When I send gRPC request "ConversationsService/CreateConversation" with body:
    """
    id: ""
    title: "Conversation with empty ID"
    """
    Then the gRPC response should have status "INVALID_ARGUMENT"

  Scenario: Create a conversation with metadata via gRPC
    When I send gRPC request "ConversationsService/CreateConversation" with body:
    """
    title: "Conversation with Metadata"
    metadata {
      fields {
        key: "project"
        value {
          string_value: "test-project"
        }
      }
      fields {
        key: "priority"
        value {
          string_value: "high"
        }
      }
    }
    """
    Then the gRPC response should not have an error
    And the gRPC response field "title" should be "Conversation with Metadata"
    And the gRPC response field "metadata.project" should be "test-project"
    And the gRPC response field "metadata.priority" should be "high"

  Scenario: Create a conversation with agent and fork metadata via gRPC
    Given I have a conversation with title "gRPC Fork Source"
    And set "sourceConversationId" to "${conversationId}"
    And I append an entry to the conversation:
    """
    {
      "contentType": "history",
      "channel": "HISTORY",
      "content": [{"role": "USER", "text": "fork source"}]
    }
    """
    And set "sourceEntryId" to "${response.body.id}"
    When I send gRPC request "ConversationsService/CreateConversation" with body:
    """
    id: "grpc-fork-target"
    title: "gRPC Fork Target"
    agent_id: "agent-alpha"
    forked_at_conversation_id: "${sourceConversationId}"
    forked_at_entry_id: "${sourceEntryId}"
    """
    Then the gRPC response should not have an error
    And the gRPC response field "id" should be "grpc-fork-target"
    And the gRPC response field "agentId" should be "agent-alpha"
    And the gRPC response field "forkedAtConversationId" should be "${sourceConversationId}"
    And the gRPC response field "forkedAtEntryId" should be "${sourceEntryId}"
    And the gRPC response field "hasResponseInProgress" should be false

  Scenario: Retry an explicit ID fork inside a started child group via gRPC
    Given I have a conversation with title "gRPC fork retry root"
    And set "grpcForkRetryRootId" to "${conversationId}"
    And set "grpcForkRetryChildId" to "00000000-0000-4000-8000-000000000803"
    And I call POST "/v1/conversations/${grpcForkRetryChildId}/entries" with body:
    """
    {
      "channel": "HISTORY",
      "contentType": "history",
      "startedByConversationId": "${grpcForkRetryRootId}",
      "content": [{"role": "USER", "text": "gRPC child fork retry anchor"}]
    }
    """
    And set "grpcForkRetryEntryId" to the json response field "id"
    When I send gRPC request "ConversationsService/CreateConversation" with body:
    """
    id: "grpc-explicit-child-fork-retry-001"
    title: "gRPC retry child fork"
    forked_at_conversation_id: "${grpcForkRetryChildId}"
    forked_at_entry_id: "${grpcForkRetryEntryId}"
    """
    Then the gRPC response should not have an error
    And set "grpcForkRetryCreatedAt" to the gRPC response field "createdAt"
    When I send gRPC request "ConversationsService/CreateConversation" with body:
    """
    id: "grpc-explicit-child-fork-retry-001"
    title: "gRPC retry child fork"
    forked_at_conversation_id: "${grpcForkRetryChildId}"
    forked_at_entry_id: "${grpcForkRetryEntryId}"
    """
    Then the gRPC response should not have an error
    And the gRPC response field "id" should be "grpc-explicit-child-fork-retry-001"
    And the gRPC response field "createdAt" should be "${grpcForkRetryCreatedAt}"
    And the gRPC response field "startedByConversationId" should be "${grpcForkRetryRootId}"

  Scenario: Update conversation metadata via gRPC
    Given I have a conversation with title "Metadata Before"
    When I send gRPC request "ConversationsService/UpdateConversation" with body:
    """
    conversation_id: "${conversationId}"
    title: "Metadata After"
    metadata {
      fields {
        key: "status"
        value { string_value: "updated" }
      }
    }
    """
    Then the gRPC response should not have an error
    Given I am authenticated as admin user "alice"
    When I send gRPC request "AdminConversationsService/GetConversation" with body:
    """
    conversation_id: "${conversationId}"
    """
    Then the gRPC response should not have an error
    And the gRPC response field "metadata.status" should be "updated"

  Scenario: List conversations via gRPC
    Given I have a conversation with title "First Conversation"
    And I have a conversation with title "Second Conversation"
    When I send gRPC request "ConversationsService/ListConversations" with body:
    """
    page {
      page_size: 10
    }
    """
    Then the gRPC response should not have an error
    And the gRPC response field "conversations" should not be null
    And the gRPC response text should match text proto:
    """
    conversations {
      title: "${response.body.conversations[0].title}"
      owner_user_id: "alice"
      access_level: OWNER
    }
    """

  Scenario: List conversations with pagination via gRPC
    Given I have a conversation with title "Conversation 1"
    And I have a conversation with title "Conversation 2"
    And I have a conversation with title "Conversation 3"
    When I send gRPC request "ConversationsService/ListConversations" with body:
    """
    page {
      page_size: 2
    }
    """
    Then the gRPC response should not have an error
    And set "firstConversationId" to the gRPC response field "conversations[0].id"
    When I send gRPC request "ConversationsService/ListConversations" with body:
    """
    page {
      page_token: "${firstConversationId}"
      page_size: 2
    }
    """
    Then the gRPC response should not have an error
    And the gRPC response field "conversations" should not be null

  Scenario: Sort and paginate conversations by updatedAt via gRPC
    Given I have a conversation with title "gRPC Conversation A"
    And set "grpcConversationAId" to "${conversationId}"
    And I set conversation "${grpcConversationAId}" timestamps to createdAt "2026-01-01T10:00:00Z" and updatedAt "2026-01-04T10:00:00Z"
    And I have a conversation with title "gRPC Conversation B"
    And set "grpcConversationBId" to "${conversationId}"
    And I set conversation "${grpcConversationBId}" timestamps to createdAt "2026-01-02T10:00:00Z" and updatedAt "2026-01-03T10:00:00Z"
    When I send gRPC request "ConversationsService/ListConversations" with body:
    """
    sort {
      field: UPDATED_AT
      direction: DESC
    }
    page { page_size: 1 }
    """
    Then the gRPC response should not have an error
    And the gRPC response field "conversations[0].id" should be "${grpcConversationAId}"
    And set "grpcSortedConversationCursor" to the gRPC response field "pageInfo.nextPageToken"
    When I send gRPC request "ConversationsService/ListConversations" with body:
    """
    sort {
      field: UPDATED_AT
      direction: DESC
    }
    page {
      page_token: "${grpcSortedConversationCursor}"
      page_size: 1
    }
    """
    Then the gRPC response should not have an error
    And the gRPC response field "conversations[0].id" should be "${grpcConversationBId}"

  Scenario: Admin sorts conversations by updatedAt via gRPC
    Given I have a conversation with title "Admin gRPC Conversation A"
    And set "adminGrpcConversationAId" to "${conversationId}"
    And I set conversation "${adminGrpcConversationAId}" timestamps to createdAt "2026-01-01T10:00:00Z" and updatedAt "2026-01-04T10:00:00Z"
    And I have a conversation with title "Admin gRPC Conversation B"
    And set "adminGrpcConversationBId" to "${conversationId}"
    And I set conversation "${adminGrpcConversationBId}" timestamps to createdAt "2026-01-02T10:00:00Z" and updatedAt "2026-01-03T10:00:00Z"
    Given I am authenticated as admin user "alice"
    When I send gRPC request "AdminConversationsService/ListConversations" with body:
    """
    owner_user_id: "alice"
    sort {
      field: UPDATED_AT
      direction: DESC
    }
    page { page_size: 10 }
    """
    Then the gRPC response should not have an error
    And the gRPC response field "conversations[0].id" should be "${adminGrpcConversationAId}"
    And the gRPC response field "conversations[1].id" should be "${adminGrpcConversationBId}"

  Scenario: List conversations with query filter via gRPC
    Given I have a conversation with title "Project Alpha Discussion"
    And I have a conversation with title "Project Beta Discussion"
    When I send gRPC request "ConversationsService/ListConversations" with body:
    """
    query: "Alpha"
    page {
      page_size: 10
    }
    """
    Then the gRPC response should not have an error
    And the gRPC response field "conversations" should not be null

  Scenario: List child conversations defaults to the REST page size via gRPC
    Given I have a conversation with title "Parent Conversation"
    And set "parentConversationId" to "${conversationId}"
    And the conversation has 25 child conversations
    When I send gRPC request "ConversationsService/ListChildConversations" with body:
    """
    conversation_id: "${parentConversationId}"
    """
    Then the gRPC response should not have an error
    And the gRPC response field "conversations" should have size 20

  Scenario: Get a conversation via gRPC
    Given I have a conversation with title "Test Conversation"
    When I send gRPC request "ConversationsService/GetConversation" with body:
    """
    conversation_id: "${conversationId}"
    """
    Then the gRPC response should not have an error
    And the gRPC response field "id" should be "${conversationId}"
    And the gRPC response field "title" should be "Test Conversation"
    And the gRPC response text should match text proto:
    """
    id: "${conversationId}"
    title: "Test Conversation"
    owner_user_id: "alice"
    access_level: OWNER
    """

  Scenario: Get non-existent conversation via gRPC
    When I send gRPC request "ConversationsService/GetConversation" with body:
    """
    conversation_id: "00000000-0000-0000-0000-000000000000"
    """
    Then the gRPC response should have status "NOT_FOUND"

  Scenario: Admin get conversation exposes admin fields via gRPC
    Given I am authenticated as agent with API key "test-agent-key"
    And set "expectedClientId" to the current client ID
    When I send gRPC request "ConversationsService/CreateConversation" with body:
    """
    title: "Admin gRPC Payload"
    metadata {
      fields {
        key: "project"
        value {
          string_value: "grpc-admin"
        }
      }
    }
    """
    Then the gRPC response should not have an error
    And set "adminConversationId" to the gRPC response field "id"
    Given I am authenticated as admin user "alice"
    When I send gRPC request "AdminConversationsService/GetConversation" with body:
    """
    conversation_id: "${adminConversationId}"
    """
    Then the gRPC response should not have an error
    And the gRPC response field "clientId" should be "${expectedClientId}"
    And the gRPC response field "metadata.project" should be "grpc-admin"

  Scenario: Get conversation without access via gRPC
    Given there is a conversation owned by "bob"
    When I send gRPC request "ConversationsService/GetConversation" with body:
    """
    conversation_id: "${conversationId}"
    """
    Then the gRPC response should have status "PERMISSION_DENIED"

  Scenario: Archived conversations can be listed via archive filter
    Given I have a conversation with title "To Be Deleted"
    And I send gRPC request "ConversationsService/UpdateConversation" with body:
    """
    conversation_id: "${conversationId}"
    archived: true
    """
    Then the gRPC response should not have an error
    When I send gRPC request "ConversationsService/ListConversations" with body:
    """
    archived: ARCHIVE_FILTER_ONLY
    page {
      page_size: 10
    }
    """
    Then the gRPC response should not have an error
    And the gRPC response field "conversations" should have size 1
    And the gRPC response field "conversations[0].archived" should be true

  Scenario: Conversation response does not contain conversation_group_id via gRPC
    When I send gRPC request "ConversationsService/CreateConversation" with body:
    """
    title: "Test Conversation"
    """
    Then the gRPC response should not have an error
    And the gRPC response should not contain field "conversationGroupId"

  Scenario: Archiving a conversation archives all forks via gRPC
    Given I have a conversation with title "Root Conversation"
    And set "rootConversationId" to "${conversationId}"
    And I append an entry to the conversation:
    """
    {
      "contentType": "message",
      "content": [{"type": "text", "text": "First entry"}]
    }
    """
    And set "entryId" to "${response.body.id}"
    When I fork the conversation at entry "${entryId}"
    And set "forkConversationId" to "${response.body.id}"
    When I send gRPC request "ConversationsService/UpdateConversation" with body:
    """
    conversation_id: "${rootConversationId}"
    archived: true
    """
    Then the gRPC response should not have an error
    When I send gRPC request "ConversationsService/GetConversation" with body:
    """
    conversation_id: "${rootConversationId}"
    """
    Then the gRPC response should not have an error
    And the gRPC response field "archived" should be true
    When I send gRPC request "ConversationsService/GetConversation" with body:
    """
    conversation_id: "${forkConversationId}"
    """
    Then the gRPC response should not have an error
    And the gRPC response field "archived" should be true

  Scenario: Admin gRPC inspection is recorded with principal, role, target and justification
    Given there is a conversation owned by "bob"
    And I am authenticated as admin user "alice"
    When I send gRPC request "AdminConversationsService/GetConversation" with body:
    """
    conversation_id: "${conversationId}"
    justification: "grpc-case-42"
    """
    Then the gRPC response should not have an error
    And an admin audit record should contain all of:
    """
    userID=alice
    role=admin
    status=OK
    /memory.v1.AdminConversationsService/GetConversation
    conversationID=${conversationId}
    justification=grpc-case-42
    """

  Scenario: Auditor gRPC inspection is recorded with the auditor role
    Given there is a conversation owned by "bob"
    And I am authenticated as auditor user "charlie"
    When I send gRPC request "AdminConversationsService/GetConversation" with body:
    """
    conversation_id: "${conversationId}"
    """
    Then the gRPC response should not have an error
    And an admin audit record should contain all of:
    """
    userID=charlie
    role=auditor
    conversationID=${conversationId}
    """

  Scenario: Denied non-admin gRPC inspection is recorded as role none and returns no content
    Given there is a conversation owned by "bob"
    And I am authenticated as user "bob"
    When I send gRPC request "AdminConversationsService/GetConversation" with body:
    """
    conversation_id: "${conversationId}"
    """
    Then the gRPC response should have status "PERMISSION_DENIED"
    And the gRPC response should not contain field "id"
    And an admin audit record should contain all of:
    """
    userID=bob
    role=none
    status=PermissionDenied
    conversationID=${conversationId}
    """
    And no admin audit record should contain all of:
    """
    userID=bob
    role=admin
    conversationID=${conversationId}
    """

  Scenario: Non-admin cannot list conversations through the admin gRPC service
    Given there is a conversation owned by "bob"
    And I am authenticated as user "bob"
    When I send gRPC request "AdminConversationsService/ListConversations" with body:
    """
    """
    Then the gRPC response should have status "PERMISSION_DENIED"
    And the gRPC response should not contain field "conversations"
    And an admin audit record should contain all of:
    """
    userID=bob
    role=none
    ListConversations
    status=PermissionDenied
    """

  Scenario: Admin gRPC inspection records a client-supplied non-UUID conversation ID
    Given set "stringTargetSuffix" to a new UUID
    When I send gRPC request "ConversationsService/CreateConversation" with body:
    """
    id: "audit-target-${stringTargetSuffix}"
    title: "String ID target"
    """
    Then the gRPC response should not have an error
    Given I am authenticated as admin user "alice"
    When I send gRPC request "AdminConversationsService/GetConversation" with body:
    """
    conversation_id: "audit-target-${stringTargetSuffix}"
    """
    Then the gRPC response should not have an error
    And an admin audit record should contain all of:
    """
    userID=alice
    role=admin
    conversationID=audit-target-${stringTargetSuffix}
    """

  Scenario: Non-admin cannot inspect entries through the admin gRPC service
    Given there is a conversation owned by "bob"
    And I am authenticated as user "bob"
    When I send gRPC request "AdminEntriesService/ListEntries" with body:
    """
    conversation_id: "${conversationId}"
    """
    Then the gRPC response should have status "PERMISSION_DENIED"
    And the gRPC response should not contain field "entries"
    And an admin audit record should contain all of:
    """
    userID=bob
    role=none
    AdminEntriesService/ListEntries
    status=PermissionDenied
    conversationID=${conversationId}
    """

  Scenario: Non-admin cannot inspect memories through the admin gRPC service
    Given I am authenticated as user "bob"
    When I send gRPC request "AdminMemoriesService/ListMemories" with body:
    """
    """
    Then the gRPC response should have status "PERMISSION_DENIED"
    When I send gRPC request "AdminMemoriesService/GetMemory" with body:
    """
    id: "0123456789abcdef"
    """
    Then the gRPC response should have status "PERMISSION_DENIED"
    And an admin audit record should contain all of:
    """
    userID=bob
    role=none
    AdminMemoriesService/GetMemory
    status=PermissionDenied
    """
