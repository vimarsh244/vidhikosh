-- Each of these answers a page's question from the index alone. Without them
-- the page read a whole table: seconds, when the disk is busy.

-- How many documents each law and kind has.
CREATE INDEX documents_counts ON documents(law, kind, state, date) WHERE hidden=0;
-- Which provisions of an Act are cited: "16(2)@cgst-act" is found by its Act.
CREATE INDEX refs_act ON refs(kind, substr(norm, instr(norm,'@')+1), norm, document_id) WHERE instr(norm,'@')>0;
-- What a source has brought in, and when.
CREATE INDEX document_sources_seen ON document_sources(source, first_seen, document_id);

-- The numbers documents carry themselves, a tenth of all references. Without
-- it, finding whose number it is reads every mention of that number.
CREATE INDEX refs_own ON refs(norm, kind, law, document_id) WHERE own=1;
