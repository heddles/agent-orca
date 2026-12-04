-- 0032: an abstention, the third case outcome besides pass and fail.
--
-- An expression grader may abstain (an answer that hands the case to a person).
-- eval_grades.abstained records that grader's abstention; eval_results.abstained
-- the case's: no required grader failed and one abstained. case_pass stays false
-- on an abstained result, and the summary counts it apart from the pass rate.
ALTER TABLE eval_grades ADD COLUMN IF NOT EXISTS abstained boolean NOT NULL DEFAULT false;
ALTER TABLE eval_results ADD COLUMN IF NOT EXISTS abstained boolean NOT NULL DEFAULT false;
